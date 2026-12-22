"use client"

import { useEffect, useRef, useState, type ReactNode } from "react"
import { useContentPreview, type SheetPreview } from "@/hooks/use-content-preview"
import { cn } from "@/lib/utils"

interface ContentPreviewProps {
  workspaceId: string
  /** A Page's slug, or `@` and its id. */
  pageRef: string
  /** What the card draws without a preview. */
  fallback: ReactNode
  /** What it draws until the answer is known; the fallback unless it would say there is none. */
  waiting?: ReactNode
  /** Changes when the content does, so an open card asks again. */
  revision?: string
  /** The frame's size. The preview fills it and never changes it. */
  className?: string
}

/**
 * The content of a Page inside a card. It asks the server only once the card
 * is on the screen, and holds no control of its own: the card around it is
 * what a person opens. It is hidden from assistive technology, which gets the
 * card's name.
 */
export function ContentPreview({ workspaceId, pageRef, fallback, waiting = fallback, revision, className }: ContentPreviewProps) {
  const frame = useRef<HTMLDivElement>(null)
  // null: this browser cannot tell what is on the screen, so nothing is asked.
  const [seen, setSeen] = useState<boolean | null>(false)
  useEffect(() => {
    const element = frame.current
    if (seen || !element) return
    if (typeof IntersectionObserver === "undefined") { setSeen(null); return }
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) setSeen(true) })
    observer.observe(element)
    return () => observer.disconnect()
  }, [seen])
  return <div ref={frame} aria-hidden="true" data-content-preview="" className={cn("relative overflow-hidden", className)}>
    {seen ? <Answer workspaceId={workspaceId} pageRef={pageRef} revision={revision} fallback={fallback} waiting={waiting} /> : seen === null ? fallback : waiting}
  </div>
}

function Answer({ workspaceId, pageRef, revision, fallback, waiting }: Omit<ContentPreviewProps, "className">) {
  const { data, isPending, isError } = useContentPreview(workspaceId, pageRef, revision)
  // A failed request also means access may be gone: earlier content is not kept on the screen.
  if (isError) return fallback
  if (isPending || data.state === "pending") return waiting
  return data.state === "ready" ? <SheetCorner sheet={data.sheet} /> : fallback
}

/** The first cells at one readable size; the frame cuts off what does not fit. */
function SheetCorner({ sheet }: { sheet: SheetPreview }) {
  return <div data-sheet-preview="" className="absolute inset-0 grid content-start overflow-hidden bg-card text-left">
    {sheet.rows.map((row, r) => <div key={r} className="flex">
      {row.map((cell, c) => <span key={c} className="h-[18px] w-[72px] shrink-0 truncate border-b border-r border-border px-1 text-micro leading-[18px] text-foreground">{cell}</span>)}
    </div>)}
  </div>
}
