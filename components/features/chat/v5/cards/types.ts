import type { ReactNode } from "react"
import type { DecisionRef } from "@/lib/chat-e2-cards"
import type { DocumentChatResult } from "@/hooks/use-document-chat-results"
import type { ViewerTarget } from "../../artifact-viewer/types"
import type { MemoryReviewScope } from "@/lib/chat-v5-api"

/**
 * Everything a v5 card needs from the chat it sits in. The SHELL builds one of
 * these per chat (see README.md) from data the panel already loads; the cards
 * never fetch the conversation themselves.
 */
export interface V5CardContext {
  workspaceId: string
  chatId: string
  /** The chat's agent: Craft change confirmations are addressed through it. Absent, no confirmation card. */
  agentId?: string
  /** The signed-in viewer. */
  userId: string
  /** Display name of the agent in this chat ("Scout"). */
  agentName: string
  /** Small avatar for the question card header; optional. */
  agentAvatar?: ReactNode
  /** The agent's crew, for skills ("Save to Skills · Research crew can use it"). */
  crewId?: string
  crewName?: string
  /** Workspace role of the viewer (OWNER, ADMIN, MANAGER, MEMBER, VIEWER). */
  viewerRole?: string

  /** `useChatDecisions(...).references` — the authorized decision snapshot. */
  decisions: readonly DecisionRef[]
  /** `useChatDecisions(...).rechecking` — actions are held while true. */
  decisionsRechecking?: boolean
  reconcileDecisions: () => void
  evictDecision: (type: DecisionRef["decision"]["source"]["type"], id: string) => void

  /** `useDocumentChatResults(...).data?.results` — server-verified saved documents. */
  documents?: readonly DocumentChatResult[]

  /**
   * What holds every run in this chat (the run preflight): a pending approval
   * cannot start a run until this is fixed, so it is not offered yet.
   */
  runBlocked?: "missing_credential" | "budget_reached" | null

  /** True while the assistant turn being rendered is streaming. */
  turnStreaming?: boolean

  /**
   * Sends an ordinary user message (the same path as the composer). Used to
   * deliver a question's answer to the agent as its next turn. Return false
   * when the message was not sent (busy, offline); the card then offers to
   * send it again.
   */
  sendMessage?: (text: string) => boolean | Promise<boolean>
  /**
   * Whether a later user message already exists after this decision's turn,
   * i.e. the agent has been given an answer. Return undefined when unknown;
   * the card only says "hasn't received" on a definite false.
   */
  answerDelivered?: (reference: DecisionRef) => boolean | undefined

  /** Opens a document or sheet in the right panel (P4); `opener` gets focus back. */
  onOpenDocument?: (target: ViewerTarget, opener: HTMLElement) => void
  /** Opens a routine draft in the routine editor, where it is published. */
  onOpenRoutineDraft?: (editorUrl: string) => void
  /** Opens a staged skill for editing before it is saved. */
  onEditSkill?: (proposal: { crewId: string; fileName: string; slug?: string; name: string; description: string; body?: string }) => void

  /**
   * "Remember from this chat" (memory-proposal-card.tsx), in the person's own
   * private agent chat only. Absent, a propose_memory call stays an activity row.
   */
  memoryReview?: {
    agentId: string
    /** The newest propose_memory call in the thread; older cards show as replaced. */
    latestPartId?: string
    /** The scope of the newest request (the card's scope picker). */
    scope: "all" | "since"
    /** Sends a new request (the scope picker); absent while it cannot be sent. */
    request?: (scope?: MemoryReviewScope) => boolean | Promise<boolean>
    /** Opens the Memory tab. */
    onOpenMemory?: () => void
  }

  /** Text of a message by id, for the approval's action preview. */
  messageText?: (messageId: string) => string | undefined
  /** Display name for a user id (who answered or decided). */
  userName?: (userId: string) => string | undefined
  /**
   * Overrides the standing "Always allow in <place>" offer for an approval.
   * Left undefined, the card uses the source's own `can_always_allow` and
   * `always_allow` (a routine gate) and records it with `recordAlwaysAllow`.
   */
  alwaysAllow?: (reference: DecisionRef) => { place: string; allow: () => Promise<boolean> } | null
}
