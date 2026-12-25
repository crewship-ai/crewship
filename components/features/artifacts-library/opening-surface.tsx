"use client"

import { useState, type ReactNode } from "react"
import { useLongWait } from "@/hooks/use-long-wait"
import { useContentPreview } from "@/hooks/use-content-preview"
import { SheetCorner } from "./content-preview"

export { useLongWait }

/**
 * What a person sees from the click until the editor has drawn the document: the last prepared
 * preview, where there is one, and after a moment one quiet line. The preview waits for the
 * server's answer to this opening, whatever a card already holds, and goes with this element,
 * so it never outlives a refused opening. Where only the version before has a preview, a line
 * above it says that the latest one is still coming.
 */
export function OpeningSurface({ workspaceId, pageId, humanId, preview = true, text = true }: { workspaceId: string; pageId: string; humanId: string
  /** Ask for the prepared preview. */
  preview?: boolean
  /** Off where something else on the screen already says what it waits for. */
  text?: boolean }) {
  const long = useLongWait(true)
  const line = (drawn: boolean) => <p role="status" className={drawn ? "absolute bottom-3 right-3 text-xs" : "absolute inset-x-0 top-3 flex justify-center text-sm"}>
    {long && text && <span className="rounded-md border bg-popover px-3 py-1.5 text-muted-foreground shadow-sm">Opening…</span>}
  </p>
  return <div data-testid="opening-surface" className="absolute inset-0 z-10 overflow-hidden bg-background">
    {preview ? <LastPreview key={JSON.stringify([humanId, workspaceId, pageId])} workspaceId={workspaceId} pageId={pageId} humanId={humanId} waiting={line} /> : line(false)}
  </div>
}

/** Tells the openings of this page apart. */
let openings = 0

function LastPreview({ workspaceId, pageId, humanId, waiting }: { workspaceId: string; pageId: string; humanId: string
  /** The line of an ordinary opening. */
  waiting: (drawn: boolean) => ReactNode }) {
  const [opening] = useState(() => JSON.stringify([humanId, ++openings]))
  const now = useContentPreview(workspaceId, `@${pageId}`, undefined, opening)
  // Right after a save the new version has no picture yet: the look before it stays meanwhile.
  const earlier = now?.state === "pending"
  const answer = earlier ? now.last : now
  const [broken, setBroken] = useState("")
  const [loaded, setLoaded] = useState("")
  if (answer?.state !== "ready") return waiting(false)
  const look = "absolute inset-x-0 bottom-0 " + (earlier ? "top-9" : "top-0")
  const line = !earlier ? waiting("sheet" in answer || ("picture" in answer && loaded === answer.picture.src)) : <p role="status" className="absolute inset-x-0 top-0 flex h-9 items-center border-b bg-background px-3 text-sm text-muted-foreground">Earlier preview – loading the latest version…</p>
  if ("sheet" in answer) return <><div aria-hidden="true" inert data-opening-preview="" className={look}><SheetCorner sheet={answer.sheet} /></div>{line}</>
  if (!("picture" in answer) || broken === answer.picture.src) return waiting(false)
  return <><div aria-hidden="true" inert data-opening-preview="" className={look + " bg-muted p-3"}>
    <img key={answer.picture.src} alt="" src={answer.picture.src} draggable={false} onLoad={() => setLoaded(answer.picture.src)} onError={() => setBroken(answer.picture.src)} className="size-full object-contain object-top" />
  </div>{line}</>
}
