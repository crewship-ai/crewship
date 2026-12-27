"use client"

import { useRef } from "react"
import { closeShortNotices, useChatShortRoom } from "@/components/layout/short-room-notices"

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
export function V5ChatSurface({ chatKey, loaded = true, header, notice, thread, composer, rightPanel, overlays }: {
  /** The open chat: another one measures its room for notices anew. */
  chatKey?: string
  /** The chat's first load is over: a notice from now on is news. */
  loaded?: boolean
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
  const column = useRef<HTMLDivElement>(null)
  useChatShortRoom(column, chatKey, loaded)
  // Typing a message can grow the box or scroll the column to the caret: bring
  // Send back (scrollTop 0 is the column's end in a short window and above a phone's keyboard). Other fields
  // in the column, such as an agent's form, must stay where they are typed in.
  const keepComposerInView = (event: React.FormEvent) => {
    if (!(event.target instanceof Element) || !event.target.matches("[data-chat-composer-input]") || !(window.matchMedia("(max-height: 640px)").matches || document.documentElement.hasAttribute("data-typing"))) return
    closeShortNotices()
    requestAnimationFrame(() => { if (column.current) column.current.scrollTop = 0 })
  }
  return (
    <div data-testid="v5-chat-surface" data-design="v5" className="relative flex h-full min-h-0 bg-background">
      {/* A short window (a phone held sideways, a phone while typing, a banner above): the column scrolls and starts at its
          end, so the composer stays in view and the header scrolls away. The thread keeps its own scroll. */}
      <div ref={column} onInputCapture={keepComposerInView} id="chat-conversation-column" data-slot="compact-chat-scroll" className="flex min-w-0 flex-1 flex-col [@media(max-height:640px)]:flex-col-reverse [@media(max-height:640px)]:overflow-y-auto [@media(max-height:640px)]:[overflow-anchor:none] max-md:in-data-typing:flex-col-reverse max-md:in-data-typing:overflow-y-auto max-md:in-data-typing:[overflow-anchor:none]">
        <div className="flex min-h-0 flex-1 flex-col [@media(max-height:640px)]:min-h-min max-md:in-data-typing:min-h-min">
          {header}
          {notice}
          <div data-slot="chat-transcript" className="flex min-h-0 flex-1 flex-col overflow-hidden [@media(max-height:640px)]:min-h-24 [@media(max-height:640px)]:basis-0 [@media(max-height:640px)]:[contain:size] max-md:in-data-typing:min-h-24 max-md:in-data-typing:basis-0 max-md:in-data-typing:[contain:size]">{thread}</div>
          {composer}
        </div>
      </div>
      {rightPanel}
      {overlays}
    </div>
  )
}
