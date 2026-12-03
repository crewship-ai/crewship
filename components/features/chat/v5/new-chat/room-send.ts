/**
 * The first send to a person, a group or a channel (PRD N3, N4, N5).
 *
 * Nothing is created until Send. Send then creates the room once (a direct
 * message is idempotent on the server; a group or channel is remembered here
 * by the draft so a retry never makes a second one), adds the channel's
 * agents, and posts the first message with the draft's key as its
 * `client_id`, which the server de-duplicates.
 */

import { conversationRequest, type WorkspaceConversation } from "@/hooks/use-workspace-conversations"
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

export interface RoomSendResult { roomId: string; sentMessage: boolean }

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

export class RoomSend {
  private key: string | null = null
  private roomId: string | null = null
  private agentsAdded = new Set<string>()
  private targetSig: string | null = null
  private inflight: Promise<RoomSendResult> | null = null
  private done: RoomSendResult | null = null

  constructor(private readonly request: Request = conversationRequest) {}

  get pending(): boolean { return this.inflight !== null }
  get requestKey(): string | null { return this.key }

  reset(): void {
    if (this.inflight) return
    this.key = null
    this.roomId = null
    this.agentsAdded.clear()
    this.targetSig = null
    this.done = null
  }

  /** mentionedAgentIds: the channel agents the first message asks; only those added to a public channel are sent. */
  send(workspaceId: string, target: RoomTarget, text: string, mentionedAgentIds: string[] = []): Promise<RoomSendResult> {
    if (this.done) return Promise.resolve(this.done)
    if (this.inflight) return this.inflight
    const sig = JSON.stringify(target)
    // A changed recipient before anything was created starts afresh; after a room exists, it stays the draft's.
    if (this.targetSig !== null && this.targetSig !== sig && !this.roomId) this.reset()
    this.targetSig ??= sig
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
      else if (target.kind === "group") room = await this.request<WorkspaceConversation>(workspaceId, "conversations", { title: target.title.trim(), kind: "group", member_ids: target.memberIds })
      else if (target.visibility === "private") room = await this.request<WorkspaceConversation>(workspaceId, "conversations", privateChannelBody(target.name, target.memberIds ?? []))
      else room = await this.request<WorkspaceConversation>(workspaceId, "conversations", { title: target.name.trim(), kind: "channel", member_ids: [] })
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
    if (content) await this.request(workspaceId, `conversations/${encodeURIComponent(roomId)}/messages`, { client_id: this.key, content, ...(asked.length ? { mentioned_agent_ids: asked } : {}) })
    return { roomId, sentMessage: !!content }
  }
}
