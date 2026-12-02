"use client"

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
export function V5ChatSurface({ header, notice, thread, composer, rightPanel, overlays }: {
  header: React.ReactNode
  notice?: React.ReactNode
  thread: React.ReactNode
  composer: React.ReactNode
  /**
   * PANEL's region (rail, panel, resize handle, tablet overlay, phone sheet and
   * the hosted document). It lays itself out beside the column and stays
   * mounted, so an open document survives the panel closing (P14).
   */
  rightPanel?: React.ReactNode
  /** Dialogs and palettes. */
  overlays?: React.ReactNode
}) {
  return (
    <div data-testid="v5-chat-surface" data-design="v5" className="relative flex h-full min-h-0 bg-background">
      <div id="chat-conversation-column" className="flex min-w-0 flex-1 flex-col">
        {header}
        {notice}
        <div className="flex min-h-0 flex-1 flex-col overflow-hidden">{thread}</div>
        {composer}
      </div>
      {rightPanel}
      {overlays}
    </div>
  )
}
