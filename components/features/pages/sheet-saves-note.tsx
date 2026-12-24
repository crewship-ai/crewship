"use client"

import * as React from "react"
import { Button } from "@/components/ui/button"
import { SHEET_SAVES_MORE, SHEET_SAVES_SHORT } from "./sheet-save-limits"

/** Beside a Sheet being edited, until it is read: how to type a value, and what saving keeps on request. */
export function SheetSavesNote({ onRead }: { onRead: () => void }) {
  const [open, setOpen] = React.useState(false)
  const more = React.useId()
  return <div role="note" data-craft-banner="sheet-saves" className="flex flex-wrap items-center gap-2 border-y px-3 py-2 text-sm">
    <p className="min-w-0 flex-1">{SHEET_SAVES_SHORT}{" "}
      <button type="button" className="underline underline-offset-4" aria-expanded={open} aria-controls={open ? more : undefined} onClick={() => setOpen(value => !value)}>Learn more</button>
    </p>
    <Button size="sm" variant="outline" onClick={onRead}>Got it</Button>
    {open && <div id={more} className="basis-full space-y-1 text-muted-foreground">{SHEET_SAVES_MORE.map(text => <p key={text}>{text}</p>)}</div>}
  </div>
}
