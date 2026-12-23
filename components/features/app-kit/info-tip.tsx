import { useEffect, useId, useRef, useState } from "react"
import { Info } from "lucide-react"
import { useAppKit } from "./context"

/** A short explanation beside a title, in the author's words. It opens on a click, so it works by touch and by keyboard too. */
export function InfoTip({ about, text }: { about: string; text?: string }) {
  const { words } = useAppKit()
  const [open, setOpen] = useState(false)
  const id = useId(), place = useRef<HTMLSpanElement>(null)
  useEffect(() => {
    if (!open) return
    const outside = (event: Event) => { if (!place.current?.contains(event.target as Node)) setOpen(false) }
    document.addEventListener("pointerdown", outside)
    document.addEventListener("focusin", outside)
    return () => { document.removeEventListener("pointerdown", outside); document.removeEventListener("focusin", outside) }
  }, [open])
  if (!text) return null
  return <span ref={place} className="app-info" onKeyDown={event => { if (event.key === "Escape" && open) { event.stopPropagation(); setOpen(false) } }}>
    <button type="button" aria-label={words.explain(about)} aria-expanded={open} aria-controls={id} onClick={() => setOpen(!open)}><Info aria-hidden="true" className="size-4" /></button>
    <span id={id} role="status" className="app-info-text" hidden={!open}>{open && text}</span>
  </span>
}
