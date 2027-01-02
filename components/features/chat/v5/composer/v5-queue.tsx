"use client"

import { useContext, useId } from "react"
import { Clock, Pause, Pencil, Send, X } from "lucide-react"
import { V5RunHeldContext, type V5RunHeld } from "./run-held"
import type { ChatQueueItem, ChatQueueState } from "@/lib/chat-v5-api"
import { cn } from "@/lib/utils"

export interface V5QueueProps {
  state: ChatQueueState
  /** The signed-in person: only an item's author may remove it or send it now (the server enforces it too). */
  userId: string | null
  agentName?: string
  editingItemId?: string | null
  /** The words of a saved message of this chat, for one that waits for a free run place. */
  messageText?: (messageId: string) => string | undefined
  /** Takes the item, or the saved message with this id, off the queue. */
  onRemove: (itemId: string) => void
  onSendNow: (itemId: string) => void
  /** Takes the item out of the queue and puts its text back in the composer (text-only items). */
  onEdit?: (item: ChatQueueItem) => void
}

const receivedTime = new Intl.DateTimeFormat("en-GB", {
  day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit", timeZoneName: "short",
})

function pauseHint(item: ChatQueueItem, mine: boolean): string {
  if (!mine) return "Only the author can resume or remove this message."
  switch (item.notRunReason) {
    case "author_busy":
      return "Your previous message was still running. Once it finishes, choose Send now."
    case "authority_required":
      return "Choose Send now to confirm your access again."
    case "authority_revoked":
      return "Access to the chat or agent was denied. Restore access before choosing Send now."
    default:
      return "Choose Send now to resume this message or Remove to discard it."
  }
}

function firstLine(text: string): string {
  const line = text.trim().split("\n")[0] ?? ""
  return line.length > 140 ? `${line.slice(0, 139)}…` : line
}

function stateLabel(item: ChatQueueItem): string {
  if (item.state === "starting") return "Starting"
  if (item.state === "paused") return "Paused"
  return "Queued"
}

/** The server's `held_reason` for a missing model credential. */
export const HELD_MODEL_CREDENTIAL = "model_credential_missing"

/** The server's `held_reason` while the agent is free but its crew or the server is full. */
export const HELD_CREW_CAPACITY = "crew_capacity"
export const HELD_SERVER_CAPACITY = "server_capacity"

/**
 * The queue's one-line status. A `queued` item starts on its own, so only a
 * paused queue asks for "Send now". A Stop, a failed run, or a server restart
 * while the chat waited for its own reply pauses the queue (the server then
 * sends `paused`); only a queue that waited for the agent to finish elsewhere
 * stays `queued` across a restart, so the default text promises nothing about
 * restarts.
 * The server's `held_reason` wins over the run preflight; an unknown reason
 * reads as a generic wait for the agent.
 */
export function queueStatusText(state: Pick<ChatQueueState, "paused" | "heldReason">, held: V5RunHeld, agentName?: string): string {
  const who = agentName?.trim() || "the agent"
  if (state.paused) return "Paused: these wait until you send one now."
  if (state.heldReason === HELD_MODEL_CREDENTIAL) {
    return "Waiting for a model credential: these start on their own once one is added, in this order."
  }
  if (state.heldReason === HELD_CREW_CAPACITY) {
    return "Waiting for a free place in the crew: it already runs as many agents as it can at once. These start on their own, in this order."
  }
  if (state.heldReason === HELD_SERVER_CAPACITY) {
    return "Waiting for a free place on the server. These start on their own, in this order."
  }
  if (state.heldReason) return `Waiting for ${who}: these start on their own once ${who} can run, in this order.`
  if (held) return `Runs once ${who} can run, in this order.`
  return `Runs after ${who} finishes, in this order. They start on their own.`
}

/** Saved messages that wait for a run place come first: the queue runs after them. One that starts is a run, not a queue entry. */
function waitingEntries(state: ChatQueueState, messageText?: (messageId: string) => string | undefined): ChatQueueItem[] {
  return (state.placeWaits ?? []).filter((wait) => wait.state === "waiting").map((wait) => ({
    id: wait.messageId, chatId: wait.chatId, userId: wait.userId, content: messageText?.(wait.messageId) || "Saved message",
    attachments: [], position: 0, state: "queued", createdAt: wait.createdAt,
  }))
}

/**
 * Messages sent while the agent was answering (B4), above the composer in run
 * order. Each runs after the current reply. After a Stop or a failed run they
 * wait (paused) until their author sends one now or removes it. When the
 * server holds them (`held_reason`) the status line says what they wait for.
 */
export function V5Queue({ state, userId, agentName, editingItemId, messageText, onRemove, onSendNow, onEdit }: V5QueueProps) {
  const held = useContext(V5RunHeldContext)
  const statusId = useId()
  const waiting = waitingEntries(state, messageText)
  const entries = [...waiting, ...state.items]
  if (entries.length === 0) return null
  return (
    <section aria-label="Queued messages" aria-describedby={statusId} data-testid="v5-queue" data-held-reason={state.paused ? undefined : state.heldReason}
      className="flex flex-col gap-1 rounded-lg border bg-muted/40 px-3 py-2">
      <p id={statusId} role="status" className="text-label text-muted-foreground">
        {waiting.length > 0 && (state.paused || !state.heldReason)
          ? state.paused ? "Waiting messages start on their own. Paused ones wait until you send one now." : "These start on their own once they can run, in this order."
          : queueStatusText(state, held, agentName)}
      </p>
      <ul className="flex flex-col gap-1">
        {entries.map((item, index) => {
          const mine = !!userId && item.userId === userId
          const canAct = mine && item.state !== "starting"
          return (
            <li key={item.id} data-testid="v5-queue-item" data-state={item.state} className="flex min-w-0 flex-wrap items-center gap-2 text-body">
              {item.state === "paused"
                ? <Pause className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                : <Clock className={cn("size-3.5 shrink-0 text-muted-foreground", item.state === "starting" && "motion-safe:animate-pulse")} aria-hidden="true" />}
              <span className="sr-only">{stateLabel(item)}: </span>
              <span className="min-w-0 flex-1 truncate">{firstLine(item.content) || "Attachment"}</span>
              {canAct && item.state === "paused" && (
                <button type="button" disabled={editingItemId === item.id} onClick={() => onSendNow(item.id)}
                  className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-1 text-label text-foreground hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
                  <Send className="size-3" aria-hidden="true" />Send now
                </button>
              )}
              {canAct && onEdit && index >= waiting.length && item.attachments.length === 0 && (
                <button type="button" disabled={!!editingItemId} onClick={() => onEdit(item)} aria-label={`Edit queued message: ${firstLine(item.content)}`}
                  className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-1 text-label text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
                  <Pencil className="size-3" aria-hidden="true" />Edit
                </button>
              )}
              {canAct && (
                <button type="button" disabled={editingItemId === item.id} onClick={() => onRemove(item.id)} aria-label={`Remove queued message: ${firstLine(item.content) || "attachment"}`}
                  className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-1 text-label text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
                  <X className="size-3" aria-hidden="true" />Remove
                </button>
              )}
              {item.createdAt && item.createdAt.getTime() > 0 && (
                <time dateTime={item.createdAt.toISOString()} className="basis-full text-label tabular-nums text-muted-foreground">
                  Received {receivedTime.format(item.createdAt)}
                </time>
              )}
              {item.state === "paused" && (
                <span className="basis-full text-label text-muted-foreground">
                  {pauseHint(item, mine)}
                </span>
              )}
            </li>
          )
        })}
      </ul>
      <p className="text-label text-muted-foreground">Queue order applies to this chat only.</p>
    </section>
  )
}
