"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { ChevronRight, Lock } from "lucide-react"

import { apiFetch } from "@/lib/api-fetch"
import { fetchChatArtifactsAudience, type ChatArtifactsAudience } from "@/lib/chat-v5-api"
import { KindArt } from "@/components/features/artifacts-library/kind-art"
import type { ArtifactKind } from "@/components/features/artifacts-library/kinds"
import { usePage } from "@/hooks/use-pages"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { useArtifactStore } from "@/stores/artifact-store"

import { useChatAgent } from "../../../chat-agent-context"
import type { FileEntry } from "../../../chat-tree-row"
import { isClientArtifactPath } from "../../../artifact/artifact-scope"
import { relativeToAgent } from "../../../files/file-scope"
import { useSheetPanel } from "../../../artifact-context/sheet/sheet-panel-context"
import { conversationSheets } from "../../../artifact-context/sheet/conversation-sheets"
import { conversationRefsKey, useConversationDocuments, useConversationSheets, type ConversationDocument } from "../../../artifact-context/sheet/use-conversation-sheets"
import { artifactsItemHref } from "../../../artifact-context/artifacts-href"
import { ChatDocumentAccess } from "../../../right-panel-tabs/chat-document-access"
import { formatFileSize } from "./format"

export const ARTIFACTS_EMPTY_MADE = "Documents, sheets and pages made in this chat show up here."
export const artifactsEmptyShared = (agentName: string) => `Files ${agentName} makes or is given show up here.`
export const ARTIFACTS_NEUTRAL_FOOTER = "Each item keeps its own sharing. Open it to see who can open it."
export const artifactsAudienceFooter = (crewName: string) => `Only people in this chat and ${crewName} can open these.`

const FILE_KIND: readonly [RegExp, ArtifactKind][] = [[/^(XLSX|XLSM|XLS|CSV|TSV)$/, "sheet"], [/^(DOCX|DOC)$/, "word"], [/^PDF$/, "pdf"], [/^DXF$/, "cad"], [/^FIGCRAFT$/, "fig"], [/^PPTX$/, "presentation"]]
/** The drawing for a file, by its extension; anything else is a plain page. */
const kindOfFile = (extension: string): ArtifactKind => FILE_KIND.find(([pattern]) => pattern.test(extension))?.[1] ?? "file"

function Row({ kind, title, meta, onOpen, busy }: { kind: ArtifactKind; title: string; meta: React.ReactNode; onOpen?: () => void; busy?: boolean }) {
  const body = <><KindArt kind={kind} className="aspect-[16/10] w-16 shrink-0 rounded-lg border" /><span className="flex min-w-0 flex-1 flex-col"><b className="truncate text-body font-semibold">{title}</b><small className="truncate text-xs text-muted-foreground">{meta}</small></span></>
  return <li data-v5-artifact-item="">
    {onOpen && !busy
      ? <button type="button" onClick={onOpen} className="flex w-full items-center gap-3 rounded-xl border bg-background p-2.5 text-left outline-none transition-colors hover:border-line-strong focus-visible:ring-2 focus-visible:ring-ring">
        {body}<ChevronRight className="size-3.5 shrink-0 text-muted-foreground" aria-hidden /></button>
      : <div aria-busy={busy || undefined} className="flex w-full items-center gap-3 rounded-xl border bg-background p-2.5">{body}</div>}
  </li>
}

function SheetRow({ workspaceId, pageId }: { workspaceId: string; pageId: string }) {
  const { page } = usePage(workspaceId, `@${pageId}`)
  const panel = useSheetPanel()
  if (!page || (page.artifactKind !== "sheet" && page.nativeCraftApplication !== "gridcraft")) return null
  return <Row kind="sheet" title={page.name || "Sheet"} meta="Sheet" onOpen={panel ? () => panel.open(page.id) : undefined} />
}

const DOCUMENT_KIND: Record<string, [ArtifactKind, string]> = { wordcraft: ["word", "Word document"], cadcraft: ["cad", "Drawing"], pdfcraft: ["pdf", "PDF"], figcraft: ["fig", "Design"], deckcraft: ["presentation", "Presentation"] }

/** A document opens beside the chat; an App, or where the chat has no document panel, in Artifacts. */
function DocumentRow({ workspaceId, document }: { workspaceId: string; document: ConversationDocument }) {
  const panel = useSheetPanel()
  const [kind, label] = document.application ? DOCUMENT_KIND[document.application] ?? ["file", "Document"] as const : ["app", "App"] as const
  const open = panel?.openDocument
  return <Row kind={kind} title={document.name || label} meta={label}
    onOpen={document.application && open ? () => open(document.id) : () => window.location.assign(artifactsItemHref(workspaceId, document.id))} />
}

/**
 * Who can open the panel's items (P6 footer), from the server, for the pages
 * listed under "Made in this chat". Read again when they change and after
 * the agent's run completes; null while it loads or when it can't be read,
 * so the footer stays neutral until the server confirms.
 */
export function useArtifactsAudience(workspaceId: string | null, chatId: string | null, pageIds: readonly string[], agentId: string): ChatArtifactsAudience | null {
  const [state, setState] = useState<{ key: string; audience: ChatArtifactsAudience } | null>(null)
  const [revision, setRevision] = useState(0)
  const key = JSON.stringify([workspaceId, chatId, pageIds.slice(0, 10), revision])
  useEffect(() => {
    if (!workspaceId || !chatId) return
    let live = true
    fetchChatArtifactsAudience(chatId, workspaceId, pageIds).then(
      (audience) => { if (live && audience && typeof audience === "object") setState({ key, audience }) },
      () => { /* neutral footer */ },
    )
    return () => { live = false }
    // key holds the inputs (page ids by value) and the run.completed revision.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key])
  useRealtimeEventSafe("run.completed", useCallback((event: { payload: Record<string, unknown> }) => { if (event.payload?.agent_id === agentId) setRevision((r) => r + 1) }, [agentId]))
  return state?.key === key ? state.audience : null
}

/** The agent's output files, as the files API lists them for this reader. Provenance is not recorded yet. */
function useAgentOutputs(agentId: string, workspaceId: string | null) {
  const agent = useChatAgent()
  const [state, setState] = useState<{ key: string; files: FileEntry[] | null } | null>(null)
  const [revision, setRevision] = useState(0)
  const key = JSON.stringify([workspaceId, agentId])
  const debounce = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(() => {
    if (!workspaceId) return
    const controller = new AbortController()
    void apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/files?workspace_id=${encodeURIComponent(workspaceId)}&recursive=true`, { signal: controller.signal })
      .then(res => { if (!res.ok) throw new Error(String(res.status)); return res.json() as Promise<FileEntry[]> })
      .then(rows => { if (!controller.signal.aborted) setState({ key, files: Array.isArray(rows) ? rows : [] }) })
      .catch(() => { if (!controller.signal.aborted) setState({ key, files: null }) })
    return () => controller.abort()
  }, [agentId, workspaceId, key, revision])
  const refresh = useCallback(() => {
    if (debounce.current) clearTimeout(debounce.current)
    debounce.current = setTimeout(() => { debounce.current = null; setRevision(n => n + 1) }, 400)
  }, [])
  useEffect(() => () => { if (debounce.current) clearTimeout(debounce.current) }, [])
  useRealtimeEventSafe("run.completed", useCallback((event: { payload: Record<string, unknown> }) => { if (event.payload?.agent_id === agentId) refresh() }, [agentId, refresh]))
  const current = state?.key === key ? state : null
  const files = (current?.files ?? []).filter(file => !file.is_dir && isClientArtifactPath(relativeToAgent(file.path, agent?.crewId, agent?.slug)))
  return { loading: Boolean(workspaceId) && !current, failed: current?.files === null, files: [...new Map(files.map(f => [f.path, f] as const)).values()] }
}

/** P6: Made in this chat, Shared with <agent>, Drafting…, what shows up while empty, and the access line. */
export function V5ArtifactsTab({ agentId, agentName, crewName, workspaceId, chatId, viewerId, runActive, drafts = [], audienceConfirmed = false }: {
  agentId: string; agentName: string; crewName?: string; workspaceId: string | null; chatId: string | null; viewerId: string | null
  runActive: boolean; drafts?: string[]; audienceConfirmed?: boolean
}) {
  const sheetIds = useConversationSheets(workspaceId, chatId, workspaceId && chatId && viewerId ? conversationSheets({ userId: viewerId, workspaceId, chatId }) : [])
  const documents = useConversationDocuments(workspaceId, chatId)
  const queryClient = useQueryClient()
  // What the agent made in the run shows up here when the run ends.
  useRealtimeEventSafe("run.completed", useCallback((event: { payload: Record<string, unknown> }) => {
    if (event.payload?.agent_id === agentId) void queryClient.invalidateQueries({ queryKey: conversationRefsKey(workspaceId, chatId) })
  }, [agentId, chatId, queryClient, workspaceId]))
  const outputs = useAgentOutputs(agentId, workspaceId)
  const openArtifact = useArtifactStore(s => s.openFile)
  const shownDrafts = runActive ? drafts : []
  const listed = [...sheetIds, ...documents.map(d => d.id)]
  const audience = useArtifactsAudience(workspaceId, chatId, listed, agentId)
  // The server checks ten items at most: with more, the line stays neutral.
  const confirmed = audienceConfirmed || listed.length <= 10 && audience?.audience_confirmed === true
  const crew = (audience?.audience_confirmed && audience.crew_name) || crewName
  const made = sheetIds.length + documents.length + shownDrafts.length
  // Nothing at all yet: each section explains what will show up in it (P6 empty state).
  const nothingYet = made === 0 && outputs.files.length === 0 && !outputs.loading

  const shared = outputs.files.length > 0 || outputs.loading || outputs.failed
  const heading = "mx-1 mb-2 mt-1.5 text-micro font-semibold uppercase tracking-[0.04em] text-muted-foreground"
  const hint = "mx-1 mb-1 text-xs text-muted-foreground"

  // As in the reference (Harbor 4 · 01): both sections are always there, each says what shows up in it while it is
  // empty, and the access line closes the list. Who can open what (the authorised document listing) unfolds from it.
  return <div className="flex flex-col gap-1 p-3 text-sm">
    <section aria-labelledby="v5-art-made">
      <h3 id="v5-art-made" className={heading}>Made in this chat</h3>
      {made > 0 ? <ul className="flex flex-col gap-2">
        {shownDrafts.map(title => <Row key={`draft:${title}`} kind="docs" title={title} meta={<span className="motion-safe:animate-pulse">Drafting…</span>} busy />)}
        {workspaceId && sheetIds.map(id => <SheetRow key={id} workspaceId={workspaceId} pageId={id} />)}
        {workspaceId && documents.map(document => <DocumentRow key={document.id} workspaceId={workspaceId} document={document} />)}
      </ul> : nothingYet && <p data-testid="v5-artifacts-empty-made" className={hint}>{ARTIFACTS_EMPTY_MADE}</p>}
    </section>
    <section aria-labelledby="v5-art-shared">
      <h3 id="v5-art-shared" className={heading}>Shared with {agentName}</h3>
      {outputs.loading ? <p role="status" className={hint}>Loading…</p>
        : outputs.failed ? <p role="alert" className={hint}>These files could not be loaded.</p>
        : shared ? <ul className="flex flex-col gap-2">{outputs.files.map(file => {
          const ext = file.name.split(".").pop()?.toUpperCase() ?? ""
          return <Row key={file.path} kind={kindOfFile(ext)} title={file.name}
            meta={[ext, formatFileSize(file.size)].filter(Boolean).join(" · ")}
            onOpen={() => {
              if (!viewerId || !workspaceId) return
              useArtifactStore.getState().setOwnerScope(JSON.stringify([viewerId, workspaceId]))
              openArtifact({ id: `${agentId}:${file.path}`, agentId, path: file.path, title: file.name })
            }} />
        })}</ul>
        : <p data-testid="v5-artifacts-empty-shared" className={hint}>{artifactsEmptyShared(agentName)}</p>}
    </section>
    <div className="mx-1 mt-2.5 text-xs text-muted-foreground">
      <p data-testid="v5-artifacts-footer" className="flex items-center gap-1.5">
        <Lock className="size-3 shrink-0" aria-hidden />{confirmed && crew ? artifactsAudienceFooter(crew) : ARTIFACTS_NEUTRAL_FOOTER}
      </p>
      {workspaceId && chatId && viewerId && <details className="mt-1 pl-[18px]">
        <summary className="inline-flex min-h-6 cursor-pointer select-none items-center text-foreground underline decoration-muted-foreground/60 underline-offset-2 hover:decoration-foreground coarse:min-h-[44px]">Who can open what</summary>
        <div className="pt-2"><ChatDocumentAccess workspaceId={workspaceId} chatId={chatId} viewerId={viewerId} /></div>
      </details>}
    </div>
  </div>
}
