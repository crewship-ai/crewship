"use client"

import { MessageSquareOff } from "lucide-react"

import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

export interface ConversationUnavailableProps {
  /** Navigate back to the chat list. Without it the action is not shown. */
  onBack?: () => void
  /** Start a new chat instead (with the same agent when the page knows it). Without it the action is not shown. */
  onNewChat?: () => void
  className?: string
}

/**
 * "This conversation isn't available." (PRD ch. 7 "Conversation unavailable").
 *
 * The server answers 404 both for a deleted chat and for one the person may
 * not read, on purpose. This screen keeps that neutrality: it names neither the
 * owner nor whether the conversation exists.
 */
export function ConversationUnavailable({ onBack, onNewChat, className }: ConversationUnavailableProps) {
  return (
    <div
      role="status"
      data-slot="conversation-unavailable"
      className={cn("flex size-full flex-col items-center justify-center gap-3 p-8 text-center", className)}
    >
      <MessageSquareOff className="size-8 text-muted-foreground" aria-hidden />
      <div className="space-y-1">
        <h3 className="text-sm font-medium text-foreground">This conversation isn&rsquo;t available.</h3>
        <p className="text-sm text-muted-foreground">It may have been deleted, or you don&rsquo;t have access.</p>
      </div>
      {(onNewChat || onBack) && (
        <div className="flex flex-wrap items-center justify-center gap-2">
          {onNewChat && <Button tap size="sm" onClick={onNewChat}>New chat</Button>}
          {onBack && (
            <Button tap size="sm" variant="outline" onClick={onBack}>
              Back to chats
            </Button>
          )}
        </div>
      )}
    </div>
  )
}
