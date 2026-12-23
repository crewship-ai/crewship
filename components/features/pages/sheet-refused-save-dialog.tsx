"use client"

import * as React from "react"
import { Button } from "@/components/ui/button"
import { SHEET_UNDO_REFUSED } from "./sheet-save-limits"

/**
 * The editor would not save the last changes. Editing is paused while this is shown, so nobody goes on working
 * on something that cannot be saved. Discarding asks once more before anything is given up.
 */
export function SheetRefusedSaveDialog({ hint, busy, onUndo, onDiscard }: { hint: string; busy: boolean; onUndo(): void; onDiscard(): void }) {
  const box = React.useRef<HTMLDivElement>(null)
  React.useEffect(() => { box.current?.focus() }, [])
  return (
    <div ref={box} tabIndex={-1} role="alertdialog" aria-labelledby="sheet-refused-title" aria-describedby="sheet-refused-body" className="space-y-2 border-y px-3 py-3">
      <p id="sheet-refused-title" className="font-medium">Your last changes can&apos;t be saved</p>
      <div id="sheet-refused-body" className="space-y-1 text-sm">
        <p>Editing is paused so you don&apos;t lose more work. Go back and undo, or discard the changes made since the last save and stop editing.</p>
        <p>To undo: {SHEET_UNDO_REFUSED}</p>
        {hint && <p className="text-muted-foreground">{hint}</p>}
      </div>
      <div className="flex flex-wrap gap-2">
        <Button disabled={busy} onClick={onUndo}>Go back and undo</Button>
        <Button variant="outline" disabled={busy} onClick={onDiscard}>Discard changes…</Button>
      </div>
    </div>
  )
}
