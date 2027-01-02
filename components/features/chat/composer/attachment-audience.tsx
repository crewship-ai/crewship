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
  /** agentId → true once the server refused to share with its crew: files stay in the chat from then on. */
  shareRefused: Record<string, boolean>
  refuseShare: (agentId: string) => void
}

export const useAttachmentAudience = create<AttachmentAudienceState>()((set) => ({
  keepInChat: {},
  setKeepInChat: (agentId, keep) => set((s) => ({ keepInChat: { ...s.keepInChat, [agentId]: keep } })),
  shareRefused: {},
  refuseShare: (agentId) => set((s) => ({ shareRefused: { ...s.shareRefused, [agentId]: true } })),
}))

// With little room the line says the same in fewer words. Only the crew's name may be cut short.
const FULL = "[@media(max-height:520px)]:hidden max-md:in-data-typing:hidden"
const SHORT = "hidden min-w-0 [@media(max-height:520px)]:flex max-md:in-data-typing:flex"
const LOW_LINE = "[@media(max-height:520px)]:flex-nowrap max-md:in-data-typing:flex-nowrap"
// The button is drawn lower, a finger still has 44 px.
const LOW_BUTTON = "[@media(max-height:520px)]:min-h-6! max-md:in-data-typing:min-h-6! relative z-10 coarse:after:absolute coarse:after:inset-x-0 coarse:after:top-1/2 coarse:after:h-[44px] coarse:after:-translate-y-1/2 coarse:after:content-['']"

export interface AgentCrew {
  /** Sent with a shared file, so it only ever goes to the crew the person was shown. */
  crewId: string
  crewName: string
}

/**
 * The crew of the chat's agent, given by the chat surface that already knows
 * it (no extra request), and only when the server says this person may share
 * files with it. Otherwise nothing is said about sharing and uploads stay in
 * the chat.
 */
export const AttachmentAudienceContext = createContext<AgentCrew | null>(null)

/** True for an agent known to have no crew: it cannot run, so it would never read a file. */
export const AGENT_WITHOUT_CREW = "This agent isn't in a crew, so it can't run or read files. Add it to a crew first."
export const AgentWithoutCrewContext = createContext(false)

export function useAgentCrew(): AgentCrew | null {
  return useContext(AttachmentAudienceContext)
}

/** The value an upload sends: the crew only when this person may share with it, did not opt out and was not refused. */
export function attachmentShare(agentId: string, crew: AgentCrew | null): "crew" | "chat" {
  const { keepInChat, shareRefused } = useAttachmentAudience.getState()
  return crew && !keepInChat[agentId] && !shareRefused[agentId] ? "crew" : "chat"
}

/**
 * One line above the attachments: who will see a file attached now, and the switch. A file is shared as soon as it is
 * picked, so with little room (a phone held sideways, or while typing) the line gets shorter and lower, never hidden, and
 * what it says stays whole: who the file is shared with, or that it stays in the chat (chatqueue.RunFileAudience: a run
 * reads only its own chat's files) while a copy the agent saves in its workspace can be read by the crew's agents.
 */
export function AttachmentAudienceNotice({ agentId, crew, refusedFiles = 0, onKeepRefused }: {
  agentId: string
  crew: AgentCrew | null
  /** Files not uploaded because the server refused to share them with the crew. */
  refusedFiles?: number
  /** Upload those files to this chat only. */
  onKeepRefused?: () => void
}) {
  const withoutCrew = useContext(AgentWithoutCrewContext)
  const refused = useAttachmentAudience((s) => !!s.shareRefused[agentId])
  const keep = useAttachmentAudience((s) => !!s.keepInChat[agentId])
  const setKeep = useAttachmentAudience((s) => s.setKeepInChat)
  if (withoutCrew) return (
    <p data-testid="attachment-no-crew" className="px-3 text-micro text-muted-foreground">
      {AGENT_WITHOUT_CREW}
    </p>
  )
  if (refused && refusedFiles > 0) return (
    <p role="status" data-testid="attachment-share-refused" className="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 px-3 text-micro text-muted-foreground">
      <Lock className="size-3 shrink-0" aria-hidden />
      <span>{refusedFiles === 1 ? "The file wasn't" : `${refusedFiles} files weren't`} uploaded: you can't share files with that crew from this chat.</span>
      <button type="button" onMouseDown={(event) => event.preventDefault()} onClick={onKeepRefused}
        className="shrink-0 rounded font-medium text-foreground underline-offset-2 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
        Upload to this chat only
      </button>
    </p>
  )
  if (!crew || refused) return null
  return (
    <p data-testid="attachment-audience" data-audience={keep ? "chat" : "crew"}
      className={`flex flex-wrap items-center gap-x-1.5 gap-y-0.5 px-3 text-micro text-muted-foreground ${LOW_LINE}`}>
      {keep
        ? <><Lock className="size-3 shrink-0" aria-hidden />
          <span className={FULL}>Files you attach here stay in this chat and aren't shared with {crew.crewName}. If the agent saves a copy, its crew may be able to open that copy.</span>
          <span className={SHORT}>Files stay in this chat; agent copies may not</span></>
        : <><Users className="size-3 shrink-0" aria-hidden />
          <span className={FULL}>Files you attach here are shared with crew {crew.crewName}. The message text stays private.</span>
          <span className={SHORT}><span className="shrink-0 whitespace-pre">Files shared with crew </span><span className="truncate">{crew.crewName}</span></span></>}
      {/* Pressing it leaves the message box focused: without that a phone's tab bar comes back under the finger, the
          line moves up, and the tap lands beside the button. */}
      <button type="button" onMouseDown={(event) => event.preventDefault()} onClick={() => setKeep(agentId, !keep)}
        className={`shrink-0 rounded font-medium text-foreground underline-offset-2 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px] ${LOW_BUTTON}`}>
        {keep ? <><span className={FULL}>Share with {crew.crewName}</span><span className={SHORT}>Share with crew</span></> : "Keep in this chat"}
      </button>
    </p>
  )
}
