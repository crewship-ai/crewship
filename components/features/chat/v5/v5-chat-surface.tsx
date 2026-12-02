"use client"

import { cn } from "@/lib/utils"

/**
 * The v5 conversation surface's frame (PRD V1/V2): header, the reading
 * column, the composer, and the right panel beside them. Every part is a
 * slot so ChatPanel keeps its data and the other workstreams plug in.
 *
 *   ┌ header ───────────────────────────┬──────────┐
 *   │ notice (unavailable, shared)      │          │
 *   │ thread (scrolls)                  │  right   │
 *   │ composer                          │  panel   │
 *   └───────────────────────────────────┴──────────┘
 */
export function V5ChatSurface({ header, notice, thread, composer, rightPanel, rightPanelOpen = false, viewer, viewerOpen = false, overlays }: {
  header: React.ReactNode
  notice?: React.ReactNode
  thread: React.ReactNode
  composer: React.ReactNode
  /** The PANEL slot. Drawn beside the column on wide screens, over it on narrow ones. */
  rightPanel?: React.ReactNode
  rightPanelOpen?: boolean
  /** Today's document/Sheet/artifact viewer, kept until the panel absorbs it. */
  viewer?: React.ReactNode
  viewerOpen?: boolean
  /** Dialogs and palettes. */
  overlays?: React.ReactNode
}) {
  return (
    <div data-testid="v5-chat-surface" data-design="v5" className="relative flex h-full min-h-0 bg-background">
      <div id="chat-conversation-column" className={cn("flex min-w-0 flex-1 flex-col", viewerOpen && "max-lg:hidden")}>
        {header}
        {notice}
        <div className="flex min-h-0 flex-1 flex-col overflow-hidden">{thread}</div>
        {composer}
      </div>
      {viewer && (
        <aside id="chat-right-panel" aria-label="Viewer" hidden={!viewerOpen} className="flex min-h-0 w-full flex-col border-l lg:w-[45%] lg:max-w-[720px]">
          {viewer}
        </aside>
      )}
      {rightPanel && rightPanelOpen && !viewerOpen && (
        <aside data-testid="v5-right-panel-slot" aria-label="Side panel" className="flex min-h-0 flex-col border-l bg-background max-lg:absolute max-lg:inset-y-0 max-lg:right-0 max-lg:z-30 max-lg:w-[min(100%,420px)] max-lg:shadow-xl lg:w-[400px]">
          {rightPanel}
        </aside>
      )}
      {overlays}
    </div>
  )
}
