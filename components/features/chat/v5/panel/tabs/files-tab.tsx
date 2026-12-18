"use client"

import { useCallback, useEffect, useState } from "react"

import { CrewFilesPanel } from "@/components/features/crew-files/crew-files-panel"
import type { CrewFilesPeople } from "@/components/features/crew-files/places"
import { apiFetch } from "@/lib/api-fetch"
import { fileErrorMessage, fileRequestError, networkFileError } from "@/lib/crew-files/errors"
import type { ChatAttachment } from "@/lib/crew-files/origins"

import { CrewSharedFiles } from "./crew-shared-files"

import type { V5PanelFile } from "../types"

export { fileKindIcon } from "@/components/features/crew-files/file-kind"
export { dropStatus, uploadStatus, type FilesStatus } from "@/components/features/crew-files/status"

/** Dot-folders and dot-files (.agents, .claude, .cursor, .factory, .opencode …) stay behind "Show hidden files". */
export function hiddenFileName(name: string): boolean {
  return name.startsWith(".")
}

type AgentCrew = { status: "loading" } | { status: "error"; message: string } | { status: "none" }
  | { status: "ready"; crewId: string; crewName?: string | null; slug?: string | null; name?: string | null; people: CrewFilesPeople }

type AgentBody = {
  crew_id?: string | null; crew_name?: string | null; slug?: string | null; name?: string | null
  avatar_seed?: string | null; avatar_style?: string | null; avatar_url?: string | null
  crew?: { name?: string | null; icon?: string | null; color?: string | null; avatar_style?: string | null } | null
}

/**
 * P9, D4: the chat's Files tab is the crew file explorer as one list: this
 * chat, the agent's files and the crew's shared files, each saying who sees
 * it. What a person may do on each file is the server's answer.
 */
export function V5FilesTab({ agentId, workspaceId, chatId, onAddFileToMessage, onPreviewFile, onPreviewAttachment }: {
  agentId: string
  workspaceId: string | null
  chatId?: string | null
  onAddFileToMessage: (file: V5PanelFile) => void
  onPreviewFile?: (file: V5PanelFile, opener: HTMLButtonElement) => void
  /** A chat attachment opens as a preview in the chat; the crew is named for the explicit Open as Sheet. */
  onPreviewAttachment?: (att: ChatAttachment, crewId: string, opener: HTMLElement) => void
}) {
  const [agent, setAgent] = useState<AgentCrew>({ status: "loading" })
  const [nonce, setNonce] = useState(0)
  // This chat's attachments are listed in the explorer; the strip above leaves them out.
  const [inThisChat, setInThisChat] = useState<ReadonlySet<string>>(new Set())
  const onChatAttachmentIds = useCallback((ids: string[]) => setInThisChat(new Set(ids)), [])
  useEffect(() => {
    if (!workspaceId) return
    const controller = new AbortController()
    setAgent({ status: "loading" })
    ;(async () => {
      let response: Response
      try {
        response = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}?workspace_id=${encodeURIComponent(workspaceId)}`, { signal: controller.signal })
      } catch (error) {
        if (controller.signal.aborted) return
        throw networkFileError(error)
      }
      if (!response.ok) throw await fileRequestError(response, "read")
      const body: AgentBody = await response.json()
      if (controller.signal.aborted) return
      // The agent's own avatar and the crew's icon, the faces the rest of the app shows.
      const people: CrewFilesPeople = {
        crew: body?.crew ? { icon: body.crew.icon, color: body.crew.color } : null,
        agents: body?.slug ? [{ slug: body.slug, name: body.name || body.slug, seed: body.avatar_seed || body.slug, style: body.avatar_style || body.crew?.avatar_style, url: body.avatar_url }] : [],
      }
      setAgent(body?.crew_id ? { status: "ready", crewId: body.crew_id, crewName: body.crew?.name ?? body.crew_name, slug: body.slug, name: body.name, people } : { status: "none" })
    })().catch((error: unknown) => { if (!controller.signal.aborted) setAgent({ status: "error", message: fileErrorMessage(error) }) })
    return () => controller.abort()
  }, [agentId, workspaceId, nonce])
  if (!workspaceId || agent.status === "loading") return <p role="status" className="p-3 text-xs text-muted-foreground">Loading files…</p>
  if (agent.status === "error") return <div role="alert" className="space-y-2 p-3 text-sm"><p className="text-destructive">Files couldn’t be loaded: {agent.message}</p>
    <button type="button" onClick={() => setNonce(n => n + 1)} className="rounded-md border px-2 py-1 text-xs hover:bg-accent">Try again</button></div>
  if (agent.status === "none") return <p className="p-3 text-sm text-muted-foreground">This agent is not in a crew, so it has no crew files.</p>
  // Files people shared from their chats with the crew (#5824) sit above the explorer.
  return <div className="flex min-h-full flex-col">
    <div className="px-3 pt-3 empty:hidden"><CrewSharedFiles workspaceId={workspaceId} crewId={agent.crewId} crewName={agent.crewName} exclude={inThisChat} /></div>
    <CrewFilesPanel workspaceId={workspaceId} crewId={agent.crewId} crewName={agent.crewName} agentSlug={agent.slug} agentName={agent.name} people={agent.people}
    agentId={agentId} chatId={chatId} onChatAttachmentIds={onChatAttachmentIds}
    onPreviewAttachment={onPreviewAttachment ? (att, opener) => onPreviewAttachment(att, agent.crewId, opener) : undefined} onAddToChat={onAddFileToMessage} onPreviewFile={onPreviewFile}
    onExpand={agent.slug ? () => window.open(`/crews?agent=${encodeURIComponent(agent.slug!)}&tab=files`, "_blank", "noopener") : undefined} />
  </div>
}
