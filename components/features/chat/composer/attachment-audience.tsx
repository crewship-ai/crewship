"use client"

import { createContext, useContext } from "react"
import { Lock, Users } from "lucide-react"
import { create } from "zustand"

/**
 * Who sees a file attached in a chat (owner decision 2026-12-08).
 *
 * A file can be shared with the crew of the chat's agent while the message
 * text stays private. The choice is per agent, shown before anything is
 * attached, and sent with each upload (`share=crew|chat`); the server stores
 * it with the file. The default is the crew, because the person sees it here
 * before attaching; files attached earlier keep the rule they were uploaded
 * under.
 */
interface AttachmentAudienceState {
  /** agentId → false when the person chose to keep files in the chat. */
  keepInChat: Record<string, boolean>
  setKeepInChat: (agentId: string, keep: boolean) => void
}

export const useAttachmentAudience = create<AttachmentAudienceState>()((set) => ({
  keepInChat: {},
  setKeepInChat: (agentId, keep) => set((s) => ({ keepInChat: { ...s.keepInChat, [agentId]: keep } })),
}))

export interface AgentCrew {
  crewName: string
}

/**
 * The crew of the chat's agent, given by the chat surface that already knows
 * it (no extra request). Without a provider there is no crew to share with,
 * so nothing is shown and uploads stay in the chat.
 */
export const AttachmentAudienceContext = createContext<AgentCrew | null>(null)

export function useAgentCrew(): AgentCrew | null {
  return useContext(AttachmentAudienceContext)
}

/** The value an upload sends: the crew only when the agent has one and the person did not opt out. */
export function attachmentShare(agentId: string, crew: AgentCrew | null): "crew" | "chat" {
  return crew && !useAttachmentAudience.getState().keepInChat[agentId] ? "crew" : "chat"
}

/** One line above the attachments: who will see a file attached now, and the switch. */
export function AttachmentAudienceNotice({ agentId, crew }: { agentId: string; crew: AgentCrew | null }) {
  const keep = useAttachmentAudience((s) => !!s.keepInChat[agentId])
  const setKeep = useAttachmentAudience((s) => s.setKeepInChat)
  if (!crew) return null
  return (
    <p data-testid="attachment-audience" data-audience={keep ? "chat" : "crew"}
      className="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 px-3 text-micro text-muted-foreground">
      {keep
        ? <><Lock className="size-3 shrink-0" aria-hidden />Files you attach here aren't shared with {crew.crewName}. The agent keeps them in its workspace, which the crew's agents can open.</>
        : <><Users className="size-3 shrink-0" aria-hidden />Files you attach here are shared with crew {crew.crewName}. The message text stays private.</>}
      <button type="button" onClick={() => setKeep(agentId, !keep)}
        className="rounded font-medium text-foreground underline-offset-2 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
        {keep ? `Share with ${crew.crewName}` : "Keep in this chat"}
      </button>
    </p>
  )
}
