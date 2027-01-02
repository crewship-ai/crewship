"use client"

import { useEffect, useRef, useState, type RefObject } from "react"
import { createPortal } from "react-dom"
import { FileText, Image as ImageIcon } from "lucide-react"

/** The column the drop target covers: the thread, the notice and the composer, not the side panel. */
export const DROP_COLUMN_SELECTOR = "#chat-conversation-column"

const carriesFiles = (e: DragEvent) => Array.from(e.dataTransfer?.types ?? []).includes("Files")

/**
 * PRD C3: files dropped anywhere on the conversation column go to the chat.
 * Native listeners on the column (bubble phase) see the drag before the box's
 * own small drop zone does and stop it there, so one drop is one upload and
 * one overlay. Returns the column's box while a file drag is over it.
 */
export function useColumnDrop(anchor: RefObject<HTMLElement | null>, onFiles: (files: File[]) => void, enabled = true): DOMRect | null {
  const [rect, setRect] = useState<DOMRect | null>(null)
  const onFilesRef = useRef(onFiles)
  onFilesRef.current = onFiles

  useEffect(() => {
    const column = anchor.current?.closest<HTMLElement>(DROP_COLUMN_SELECTOR) ?? null
    if (!enabled || !column) return
    let depth = 0
    const reset = () => { depth = 0; setRect(null) }
    const enter = (e: DragEvent) => {
      if (!carriesFiles(e)) return
      depth++
      if (depth === 1) setRect(column.getBoundingClientRect())
    }
    const over = (e: DragEvent) => {
      if (!carriesFiles(e)) return
      e.preventDefault()
      e.stopPropagation()
      if (e.dataTransfer) e.dataTransfer.dropEffect = "copy"
    }
    const leave = (e: DragEvent) => {
      if (!carriesFiles(e)) return
      depth = Math.max(0, depth - 1)
      if (depth === 0) setRect(null)
    }
    const drop = (e: DragEvent) => {
      if (!carriesFiles(e)) return
      e.preventDefault()
      e.stopPropagation()
      reset()
      const files = Array.from(e.dataTransfer?.files ?? [])
      if (files.length) onFilesRef.current(files)
    }
    column.addEventListener("dragenter", enter)
    column.addEventListener("dragover", over)
    column.addEventListener("dragleave", leave)
    column.addEventListener("drop", drop)
    // A drag that ends anywhere else (Esc, dropped outside the window) clears the overlay.
    window.addEventListener("dragend", reset)
    window.addEventListener("drop", reset)
    return () => {
      column.removeEventListener("dragenter", enter)
      column.removeEventListener("dragover", over)
      column.removeEventListener("dragleave", leave)
      column.removeEventListener("drop", drop)
      window.removeEventListener("dragend", reset)
      window.removeEventListener("drop", reset)
    }
  }, [anchor, enabled])

  return rect
}

/** "Drop to add to the chat" over the column. It takes no pointer events, so the drop lands on the column. */
export function V5DropOverlay({ rect, agentName }: { rect: DOMRect | null; agentName: string }) {
  if (!rect || typeof document === "undefined") return null
  return createPortal(
    <div data-testid="v5-drop-overlay" aria-hidden="true"
      style={{ top: rect.top, left: rect.left, width: rect.width, height: rect.height }}
      className="pointer-events-none fixed z-50 flex items-center justify-center bg-background/70 p-4 backdrop-blur-sm">
      <div className="flex flex-col items-center gap-2 rounded-xl border-2 border-dashed border-primary/50 bg-card px-8 py-6 text-center shadow-sm">
        <span className="flex gap-3 text-muted-foreground">
          <FileText className="size-6" />
          <ImageIcon className="size-6" />
        </span>
        <b className="text-body font-semibold text-foreground">Drop to add to the chat</b>
        <small className="text-label text-muted-foreground">{agentName} gets them with your next message</small>
      </div>
    </div>,
    document.body,
  )
}
