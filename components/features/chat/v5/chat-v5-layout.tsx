"use client"

import { useEffect } from "react"
import { ChevronLeft, MessageSquare, Plus } from "lucide-react"
import { SubBar } from "@/components/layout/sub-bar"
import { SidebarCollapseButton, SIDEBAR_WIDTH_COLLAPSED } from "@/components/layout/sidebar-kit"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

/** Whether a key event is ⇧⌘O (⇧Ctrl+O off a Mac): New chat. */
export function isNewChatShortcut(e: Pick<KeyboardEvent, "key" | "code" | "shiftKey" | "metaKey" | "ctrlKey" | "altKey">): boolean {
  const o = e.code === "KeyO" || e.key.toLowerCase() === "o"
  return o && e.shiftKey && (e.metaKey || e.ctrlKey) && !e.altKey
}

export interface ChatV5LayoutProps {
  /** The left list: today ConversationsSidebar, later v5/list. */
  list: React.ReactNode
  /** The conversation: ChatPanel design="v5", or the empty pick state. */
  conversation: React.ReactNode
  /** The New chat surface (v5/new-chat), rendered while open. */
  newChat?: React.ReactNode
  /** Starts a new chat: opens the NEW surface when there is one, else today's path. */
  onNewChat: () => void
  /** Sub-bar description: "12 agents · 3 conversations · 40 sessions". */
  description?: string
  /** Width below which the list is its own step (the page's compact breakpoint). */
  compact: boolean
  /** Phone: which step is on screen. */
  step: "list" | "thread"
  onStepChange: (step: "list" | "thread") => void
  /** Desktop: the list is folded to a rail. */
  collapsed: boolean
  onCollapsedChange: (collapsed: boolean) => void
  /** Who the thread is with, for the phone's back row. */
  threadTitle?: string
}

/**
 * The Chat v5 page (PRD V1, ch. 5): a sub-bar with the primary New chat
 * (⇧⌘O), the list on the left (foldable), and the conversation. On a phone the
 * list and the thread are two steps of one navigation: list → thread, with a
 * back control to the list.
 */
export function ChatV5Layout({ list, conversation, newChat, onNewChat, description, compact, step, onStepChange, collapsed, onCollapsedChange, threadTitle }: ChatV5LayoutProps) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isNewChatShortcut(e)) return
      e.preventDefault()
      onNewChat()
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [onNewChat])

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
          <aside className={cn("shrink-0 overflow-hidden border-r border-foreground/[0.06] transition-all motion-reduce:transition-none", collapsed ? SIDEBAR_WIDTH_COLLAPSED : "w-[280px]")}>
            {collapsed ? (
              <div className="flex h-full flex-col items-center pt-1.5">
                <SidebarCollapseButton collapsed onToggle={() => onCollapsedChange(false)} />
              </div>
            ) : list}
          </aside>
          <div className="surface-pane min-h-0 min-w-0 flex-1 overflow-hidden">{conversation}</div>
        </div>
      )}
      {newChat}
    </div>
  )
}
