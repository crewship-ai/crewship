"use client"

import { ChevronLeft, MessageSquare, Plus } from "lucide-react"
import { SubBar } from "@/components/layout/sub-bar"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"
import { useNewChatHotkey } from "./new-chat/v5-new-chat-page"

export interface ChatV5LayoutProps {
  /** The left list (V5ConversationList). It draws its own folded rail (L7). */
  list: React.ReactNode
  /** The conversation: ChatPanel design="v5", the New chat page, or the empty pick state. */
  conversation: React.ReactNode
  /** Opens the New chat page (the sub-bar's primary button and ⇧⌘O). */
  onNewChat: () => void
  /** Sub-bar description: "12 agents · 3 conversations · 40 sessions". */
  description?: string
  /** Width below which the list is its own step (the page's compact breakpoint). */
  compact: boolean
  /** Phone: which step is on screen. */
  step: "list" | "thread"
  onStepChange: (step: "list" | "thread") => void
  /** Desktop: the list is folded to its rail (the list draws the rail and its expand button). */
  collapsed: boolean
  /** Who the thread is with, for the phone's back row. */
  threadTitle?: string
}

/**
 * The Chat v5 page (PRD V1, ch. 5): a sub-bar with the primary New chat
 * (⇧⌘O), the list on the left (foldable), and the conversation. On a phone the
 * list and the thread are two steps of one navigation: list → thread, with a
 * back control to the list.
 */
export function ChatV5Layout({ list, conversation, onNewChat, description, compact, step, onStepChange, collapsed, threadTitle }: ChatV5LayoutProps) {
  useNewChatHotkey(onNewChat)

  const newChatButton = (
    <Button size="sm" onClick={onNewChat} className="gap-1.5 coarse:min-h-[44px]" data-testid="v5-new-chat" title="New chat (⇧⌘O)" aria-keyshortcuts="Shift+Meta+O">
      <Plus className="size-4" aria-hidden="true" />
      New chat
      <kbd className="ml-1 hidden rounded border border-primary-foreground/30 px-1 font-mono text-micro opacity-80 lg:inline">⇧⌘O</kbd>
    </Button>
  )

  return (
    <div data-testid="chat-v5-layout" data-step={compact ? step : undefined} className="flex h-full min-h-0 flex-col overflow-hidden bg-card">
      <SubBar icon={MessageSquare} title="Chat" description={description} ariaLabel="Chat" actions={newChatButton} />
      {compact ? (
        <div className="min-h-0 flex-1 overflow-hidden">
          {step === "list" ? (
            <div className="h-full overflow-hidden" data-testid="v5-step-list">{list}</div>
          ) : (
            <div className="surface-pane flex h-full min-h-0 flex-col overflow-hidden" data-testid="v5-step-thread">
              <div className="flex shrink-0 items-center gap-1 border-b px-1 py-0.5">
                <button
                  type="button"
                  onClick={() => onStepChange("list")}
                  className="inline-flex items-center gap-1 rounded-md px-2 py-2.5 text-label coarse:min-h-[44px] text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50"
                  aria-label="Back to conversations"
                >
                  <ChevronLeft className="size-4" aria-hidden="true" />
                  <span>Chats</span>
                </button>
                {threadTitle && <span className="min-w-0 truncate text-label text-muted-foreground">{threadTitle}</span>}
              </div>
              <div className="min-h-0 flex-1 overflow-hidden">{conversation}</div>
            </div>
          )}
        </div>
      ) : (
        <div className="flex min-h-0 flex-1 overflow-hidden">
          <aside data-collapsed={collapsed ? "true" : undefined} className={cn("shrink-0 overflow-hidden border-r border-foreground/[0.06] transition-all motion-reduce:transition-none", collapsed ? "w-auto" : "w-[280px]")}>
            {list}
          </aside>
          <div className="surface-pane min-h-0 min-w-0 flex-1 overflow-hidden">{conversation}</div>
        </div>
      )}
    </div>
  )
}
