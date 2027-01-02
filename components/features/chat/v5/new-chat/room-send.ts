/**
 * The first send to a person, a group or a channel (PRD N3, N4, N5).
 *
 * Nothing is created until Send. Send then creates the room once (one pair has
 * one direct message; a group or channel carries the draft's key, so a retry
 * opens the one already made), adds the channel's agents, and posts the first
 * message with the same key as its `client_id`, which the server de-duplicates.
 */

import { ConversationRequestError, conversationRequest, type WorkspaceConversation } from "@/hooks/use-workspace-conversations"
import { newChatStartKey, privateChannelBody } from "@/lib/chat-v5-api"

export type RoomTarget =
  | { kind: "person"; userId: string }
  | { kind: "group"; title: string; memberIds: string[] }
  /**
   * A public channel is open to the workspace and may hold agents. A private
   * channel (`privateChannelBody`) is listed, read and notified for its
   * members only; the server refuses agents there (400), so none are sent.
   */
  | { kind: "channel"; name: string; visibility: "public" | "private"; agentIds: string[]; memberIds?: string[] }

/** earlierText: an earlier version of the message is what arrived; the text of this send did not go out. */
export interface RoomSendResult { roomId: string; sentMessage: boolean; earlierText?: boolean }

/** A send that may have reached the server; the same key continues it after a reload. */
export interface RoomSendAttempt { key: string; target: RoomTarget }

type Request = typeof conversationRequest

export function roomTargetValid(target: RoomTarget): boolean {
  if (target.kind === "person") return !!target.userId
  if (target.kind === "group") return target.memberIds.length > 0 && !!target.title.trim()
  return !!target.name.trim() && target.name.trim().length <= 120
}

/** The channel's own agents (public channels only) whose @slug or @name the text names, as the room composer's chips would. */
export function mentionedChannelAgents(text: string, agents: readonly { id: string; slug?: string | null; name?: string | null }[]): string[] {
  const escape = (v: string) => v.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
  return agents.filter((a) => [a.slug, a.name].some((label) => {
    const v = label?.trim()
    return !!v && new RegExp(`(?:^|\\s)@${escape(v)}(?=\\s|$|[.,!?;:])`, "i").test(text)
  })).map((a) => a.id)
}

/** Whether two targets are the same in every way a person can choose. A group's title only follows its members' names, which load later. */
const sameTarget = (a: RoomTarget, b: RoomTarget) => JSON.stringify(a.kind === "group" ? a.memberIds : a) === JSON.stringify(b.kind === "group" ? b.memberIds : b)

export class RoomSend {
  private key: string | null = null
  private roomId: string | null = null
  private agentsAdded = new Set<string>()
  private target: RoomTarget | null = null
  private inflight: Promise<RoomSendResult> | null = null
  private done: RoomSendResult | null = null

  constructor(private readonly request: Request = conversationRequest) {}

  get pending(): boolean { return this.inflight !== null }
  get requestKey(): string | null { return this.key }
  /** The send to continue after a reload, once one was tried. */
  get attempt(): RoomSendAttempt | null { return this.key && this.target && !this.done ? { key: this.key, target: this.target } : null }
  /** Continue a send another page of this tab tried. */
  resume(attempt: RoomSendAttempt): void {
    if (this.key) return
    this.key = attempt.key
    this.target = attempt.target
  }

  reset(): void {
    if (this.inflight) return
    this.forget()
  }

  private forget(): void {
    this.key = null
    this.roomId = null
    this.agentsAdded.clear()
    this.target = null
    this.done = null
  }

  /** mentionedAgentIds: the channel agents the first message asks; only those added to a public channel are sent. */
  send(workspaceId: string, target: RoomTarget, text: string, mentionedAgentIds: string[] = []): Promise<RoomSendResult> {
    if (this.inflight) return this.inflight
    // A changed choice is another send: the chat that was chosen is the one that is created.
    if (this.target && !sameTarget(this.target, target)) this.forget()
    if (this.done) return Promise.resolve(this.done)
    this.target ??= target
    this.key ??= newChatStartKey()
    this.inflight = this.run(workspaceId, target, text, mentionedAgentIds).then(
      (r) => { this.done = r; this.inflight = null; return r },
      (e) => { this.inflight = null; throw e },
    )
    return this.inflight
  }

  private async run(workspaceId: string, target: RoomTarget, text: string, mentionedAgentIds: string[]): Promise<RoomSendResult> {
    if (!this.roomId) {
      let room: WorkspaceConversation
      if (target.kind === "person") room = await this.request<WorkspaceConversation>(workspaceId, "conversations/direct", { user_id: target.userId })
      else if (target.kind === "group") room = await this.request<WorkspaceConversation>(workspaceId, "conversations", { title: target.title.trim(), kind: "group", member_ids: target.memberIds, client_id: this.key })
      else if (target.visibility === "private") room = await this.request<WorkspaceConversation>(workspaceId, "conversations", { ...privateChannelBody(target.name, target.memberIds ?? []), client_id: this.key })
      else room = await this.request<WorkspaceConversation>(workspaceId, "conversations", { title: target.name.trim(), kind: "channel", member_ids: [], client_id: this.key })
      this.roomId = room.id
    }
    const roomId = this.roomId
    if (target.kind === "channel" && target.visibility === "public") {
      for (const agentId of target.agentIds) {
        if (this.agentsAdded.has(agentId)) continue
        await this.request(workspaceId, `conversations/${encodeURIComponent(roomId)}/agents`, { agent_id: agentId })
        this.agentsAdded.add(agentId)
      }
    }
    const content = text.trim()
    // The first message asks the agents it @mentions, as a send from the room does.
    const asked = target.kind === "channel" && target.visibility === "public" ? [...new Set(mentionedAgentIds)].filter((id) => target.agentIds.includes(id)) : []
    if (content) {
      try {
        await this.request(workspaceId, `conversations/${encodeURIComponent(roomId)}/messages`, { client_id: this.key, content, ...(asked.length ? { mentioned_agent_ids: asked } : {}) })
      } catch (error) {
        // The key already carries other words: they were changed after a try whose answer was lost.
        if (error instanceof ConversationRequestError && error.status === 409) return { roomId, sentMessage: false, earlierText: true }
        throw error
      }
    }
    return { roomId, sentMessage: !!content }
  }
}
