"use client"

import { useEffect, useState } from "react"
import { useContentPreview } from "@/hooks/use-content-preview"
import { SheetCorner } from "./content-preview"

/** An opening shorter than this says nothing: a line that comes and goes at once only flickers. */
export const OPENING_TEXT_MS = 400

/** True once `waiting` lasted long enough to say so. */
export function useLongWait(waiting: boolean): boolean {
  const [long, setLong] = useState(false)
  useEffect(() => {
    if (!waiting) return
    const timer = setTimeout(() => setLong(true), OPENING_TEXT_MS)
    return () => { clearTimeout(timer); setLong(false) }
  }, [waiting])
  return waiting && long
}

/**
 * What a person sees from the click until the editor has drawn the document: the last prepared
 * preview, where there is one, and after a moment one quiet line. The preview waits for the
 * server's answer to this opening, whatever a card already holds, and goes with this element,
 * so it never outlives a refused opening.
 */
export function OpeningSurface({ workspaceId, pageId, humanId, preview = true, text = true }: { workspaceId: string; pageId: string; humanId: string
  /** Ask for the prepared preview. */
  preview?: boolean
  /** Off where something else on the screen already says what it waits for. */
  text?: boolean }) {
  const long = useLongWait(true)
  return <div data-testid="opening-surface" className="absolute inset-0 z-10 overflow-hidden bg-background">
    {preview && <LastPreview key={JSON.stringify([humanId, workspaceId, pageId])} workspaceId={workspaceId} pageId={pageId} humanId={humanId} />}
    <p role="status" className="absolute inset-x-0 top-3 flex justify-center text-sm">
      {long && text && <span className="rounded-md border bg-popover px-3 py-1.5 text-muted-foreground shadow-sm">Opening…</span>}
    </p>
  </div>
}

/** Tells the openings of this page apart. */
let openings = 0

function LastPreview({ workspaceId, pageId, humanId }: { workspaceId: string; pageId: string; humanId: string }) {
  const [opening] = useState(() => JSON.stringify([humanId, ++openings]))
  const answer = useContentPreview(workspaceId, `@${pageId}`, undefined, opening)
  const [broken, setBroken] = useState("")
  if (answer?.state !== "ready") return null
  if ("sheet" in answer) return <div aria-hidden="true" data-opening-preview="" className="absolute inset-0"><SheetCorner sheet={answer.sheet} /></div>
  if (!("picture" in answer) || broken === answer.picture.src) return null
  return <div aria-hidden="true" data-opening-preview="" className="absolute inset-0 bg-muted p-3">
    <img alt="" src={answer.picture.src} draggable={false} onError={() => setBroken(answer.picture.src)} className="size-full object-contain object-top" />
  </div>
}
