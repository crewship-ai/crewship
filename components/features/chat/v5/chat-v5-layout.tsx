"use client"

import { ChevronLeft, MessageSquare, Plus, SquarePen } from "lucide-react"
import { SubBar, SubBarBack } from "@/components/layout/sub-bar"
import { SecondaryPanel } from "@/components/layout/secondary-panel"
import { Button } from "@/components/ui/button"
import type { BreadcrumbItem } from "@/lib/store"
import { useNewChatHotkey } from "./new-chat/v5-new-chat-page"

export interface ChatV5LayoutProps {
  /** The left list (V5ConversationList). It draws its own folded rail (L7). */
  list: React.ReactNode
  /** The conversation: ChatPanel design="v5", the New chat page, or the empty pick state. */
  conversation: React.ReactNode
  /** Opens the New chat page (the sub-bar's primary button and ⇧⌘O). */
  onNewChat: () => void
  /** Sub-bar description: "12 agents · 40 sessions" (chatSubbarDescription). */
  description?: string
  /** Width below which the list is its own step (the page's compact breakpoint). */
  compact: boolean
  /** Phone: which step is on screen. */
  step: "list" | "thread"
  onStepChange: (step: "list" | "thread") => void
  /** Desktop: the list is folded to the panel's rail. */
  collapsed: boolean
  /** The panel's own collapse control (its toolbar's button and the folded rail). */
  onCollapsedChange?: (collapsed: boolean) => void
  /** Who the thread is with, for the phone's back row. */
  threadTitle?: string
  /**
   * A phone (09): one top row, "‹ <agent>" with New chat as an icon, in the
   * app's top bar (which keeps search and Activity, and drops its breadcrumb);
   * the thread's own header is the agent row under it. No second back row.
   */
  phone?: boolean
  /** Desktop: the path after the area in the top bar (Agents › Scout › session). */
  path?: BreadcrumbItem[]
}

/** Pressing Back leaves the focus in an open document: a person asked about unsaved text may stay and type on. */
const keepFocus = (event: React.MouseEvent) => event.preventDefault()

/**
 * The Chat v5 page (PRD V1, ch. 5): a sub-bar with the primary New chat
 * (⇧⌘O), the list on the left (foldable), and the conversation. On a phone the
 * list and the thread are two steps of one navigation: list → thread, with a
 * back control to the list.
 */
export function ChatV5Layout({ list, conversation, onNewChat, description, compact, step, onStepChange, collapsed, onCollapsedChange, threadTitle, phone = false, path }: ChatV5LayoutProps) {
  useNewChatHotkey(onNewChat)

  const phoneThread = phone && compact && step === "thread"
  const newChatButton = phone ? (
    <button type="button" onClick={onNewChat} data-testid="v5-new-chat" aria-label="New chat" title="New chat"
      className="inline-flex size-8 shrink-0 items-center justify-center rounded-md text-foreground hover:bg-accent focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:size-[44px]">
      <SquarePen className="size-4" aria-hidden="true" />
    </button>
  ) : (
    <Button size="sm" onClick={onNewChat} className="gap-1.5 coarse:min-h-[44px]" data-testid="v5-new-chat" title="New chat" aria-keyshortcuts="Shift+Meta+O">
      <Plus className="size-4" aria-hidden="true" />
      New chat
    </Button>
  )

  return (
    <div data-testid="chat-v5-layout" data-step={compact ? step : undefined} className="flex h-full min-h-0 flex-col overflow-hidden bg-card">
      <SubBar
        icon={MessageSquare}
        title="Chat"
        // Phone: the open thread is the section, drawn once in the top bar
        // after the back control; a title that differs from the area would
        // also draw a second row with the same name under the bar.
        section={phoneThread && threadTitle ? threadTitle : undefined}
        sectionText={phoneThread && threadTitle ? threadTitle : undefined}
        path={phone ? undefined : path}
        description={path && path.length > 0 ? undefined : description}
        ariaLabel="Chat"
        leading={phoneThread ? <span className="contents" onMouseDown={keepFocus}><SubBarBack label="Back to conversations" onClick={() => onStepChange("list")} /></span> : undefined}
        actions={newChatButton}
      />
      {/* One place for the conversation at every width: a tablet turned over the compact breakpoint keeps
          its open document, and the text typed into it, because nothing of the chat is mounted again. */}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        {/* Like Issues, Inbox and Activity: the list is the section's SecondaryPanel, docked in the
            layout's panel column, so it runs from the top of the page with its own 48 px toolbar
            (search, filter, collapse) and the bar above spans the conversation only. */}
        {!compact && <SecondaryPanel kind="list" id="chat" label="Conversations" collapsed={collapsed} onCollapsedChange={onCollapsedChange}>
          {list}
        </SecondaryPanel>}
        {compact && step === "list" ? (
          <div key="list" className="min-h-0 min-w-0 flex-1 overflow-hidden" data-testid="v5-step-list">{list}</div>
        ) : (
          <div key="thread" className="surface-pane flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden" data-testid={compact ? "v5-step-thread" : undefined}>
            {compact && !phone && <div className="flex shrink-0 items-center gap-1 border-b px-1 py-0.5">
              <button
                type="button"
                onMouseDown={keepFocus}
                onClick={() => onStepChange("list")}
                className="inline-flex items-center gap-1 rounded-md px-2 py-2.5 text-label coarse:min-h-[44px] text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50"
                aria-label="Back to conversations"
              >
                <ChevronLeft className="size-4" aria-hidden="true" />
                <span>Chats</span>
              </button>
              {threadTitle && <span className="min-w-0 truncate text-label text-muted-foreground">{threadTitle}</span>}
            </div>}
            <div className="min-h-0 flex-1 overflow-hidden">{conversation}</div>
          </div>
        )}
      </div>
    </div>
  )
}
