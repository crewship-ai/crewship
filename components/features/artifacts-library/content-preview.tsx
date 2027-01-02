"use client"

import { lazy, Suspense, useEffect, useRef, useState, type ReactNode } from "react"
import { useContentPreview, type PicturePreview, type SheetPreview } from "@/hooks/use-content-preview"
import { cn } from "@/lib/utils"
import { AppPage } from "./app-preview"
import { KindThumb } from "./kind-thumb"

const PanelsPreview = lazy(() => import("./panels-preview"))

interface ContentPreviewProps {
  /** A Page made of panels: the card draws them instead of asking for a prepared picture. */
  panels?: boolean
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
 * The content of a Page inside a card. It asks the server only while the card
 * is on the screen, and a card that left it holds no content. It has no control of its own: the card around it is
 * what a person opens. It is hidden from assistive technology, which gets the
 * card's name.
 */
export function ContentPreview({ workspaceId, pageRef, fallback, waiting = fallback, revision, panels = false, className }: ContentPreviewProps) {
  const frame = useRef<HTMLDivElement>(null)
  // null: this browser cannot tell what is on the screen, so nothing is asked.
  const [seen, setSeen] = useState<boolean | null>(false)
  useEffect(() => {
    const element = frame.current
    if (!element) return
    if (typeof IntersectionObserver === "undefined") { setSeen(null); return }
    const observer = new IntersectionObserver(entries => { const last = entries.at(-1); if (last) setSeen(last.isIntersecting) }, { rootMargin: "200px" })
    observer.observe(element)
    return () => observer.disconnect()
  }, [])
  return <div ref={frame} aria-hidden="true" data-content-preview="" className={cn("relative overflow-hidden", className)}>
    {seen ? panels ? <Suspense fallback={waiting}><PanelsPreview workspaceId={workspaceId} pageRef={pageRef} revision={revision} fallback={fallback} /></Suspense> : <Answer workspaceId={workspaceId} pageRef={pageRef} revision={revision} fallback={fallback} waiting={waiting} /> : seen === null ? fallback : waiting}
  </div>
}

function Answer({ workspaceId, pageRef, revision, fallback, waiting }: Omit<ContentPreviewProps, "className" | "panels">) {
  const data = useContentPreview(workspaceId, pageRef, revision)
  if (!data || data.state === "pending") return waiting
  if (data.state === "none") return data.kind === "slides" ? <KindThumb kind="slides" className="absolute inset-0 aspect-auto" /> : fallback
  if ("picture" in data) return <DocumentPicture picture={data.picture} fallback={fallback} />
  return "sheet" in data ? <SheetCorner sheet={data.sheet} /> : <AppPage page={data.page} fallback={fallback} />
}

/** A page starts at its top; a drawing, a design or a slide shows whole. */
function DocumentPicture({ picture, fallback }: { picture: PicturePreview; fallback: ReactNode }) {
  const [broken, setBroken] = useState("")
  if (broken === picture.src) return fallback
  const page = picture.kind === "word" || picture.kind === "pdf"
  return <img alt="" src={picture.src} draggable={false} data-picture-preview="" onError={() => setBroken(picture.src)}
    className={cn("absolute inset-0 size-full", picture.kind === "presentation" ? "bg-muted" : "bg-white", page ? "object-cover object-top" : "object-contain")} />
}

/** The first cells at one readable size; the frame cuts off what does not fit. */
export function SheetCorner({ sheet }: { sheet: SheetPreview }) {
  return <div data-sheet-preview="" className="absolute inset-0 grid content-start overflow-hidden bg-card text-left">
    {sheet.rows.map((row, r) => <div key={r} className="flex">
      {row.map((cell, c) => <span key={c} className="h-[18px] w-[72px] shrink-0 truncate border-b border-r border-border px-1 text-micro leading-[18px] text-foreground">{cell}</span>)}
    </div>)}
  </div>
}
