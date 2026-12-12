"use client"

import { useContext } from "react"
import { Clock, Pause, Pencil, Send, X } from "lucide-react"
import { V5RunHeldContext } from "./run-held"
import type { ChatQueueItem, ChatQueueState } from "@/lib/chat-v5-api"
import { cn } from "@/lib/utils"

export interface V5QueueProps {
  state: ChatQueueState
  /** The signed-in person: only an item's author may remove it or send it now (the server enforces it too). */
  userId: string | null
  agentName?: string
  editingItemId?: string | null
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

/**
 * Messages sent while the agent was answering (B4), above the composer in run
 * order. Each runs after the current reply. After a Stop or a failed run they
 * wait (paused) until their author sends one now or removes it.
 */
export function V5Queue({ state, userId, agentName, editingItemId, onRemove, onSendNow, onEdit }: V5QueueProps) {
  const held = useContext(V5RunHeldContext)
  if (state.items.length === 0) return null
  const who = agentName?.trim() || "the agent"
  return (
    <section aria-label="Queued messages" data-testid="v5-queue" className="flex flex-col gap-1 rounded-lg border bg-muted/40 px-3 py-2">
      <p className="text-label text-muted-foreground">
        {state.paused
          ? "Waiting for you: these run after you send one now."
          : held ? `Runs once ${who} can run, in this order.` : `Runs after ${who} finishes, in this order.`}
      </p>
      <ul className="flex flex-col gap-1">
        {state.items.map((item) => {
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
              {canAct && onEdit && item.attachments.length === 0 && (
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
