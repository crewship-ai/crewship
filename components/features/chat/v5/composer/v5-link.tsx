"use client"

import { useEffect, useRef, useState } from "react"
import { Link2, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"

/**
 * A web link the person means (C2 "Paste a link"): http or https, a host with
 * a dot (or localhost), no credentials in it. A bare "example.com/x" gets
 * https://. Returns the normalized URL, or null with nothing usable.
 */
export function normalizeLink(raw: string): string | null {
  const text = raw.trim()
  if (!text || /\s/.test(text)) return null
  const withScheme = /^[a-z][a-z0-9+.-]*:/i.test(text) ? text : `https://${text}`
  let url: URL
  try { url = new URL(withScheme) } catch { return null }
  if (url.protocol !== "http:" && url.protocol !== "https:") return null
  if (url.username || url.password) return null
  const host = url.hostname
  if (!host || (host !== "localhost" && !host.includes("."))) return null
  if (host.startsWith(".") || host.endsWith(".")) return null
  return url.toString()
}

/** Adds a link on its own line at the end of the message text. */
export function withLink(text: string, link: string): string {
  if (!text.trim()) return link
  return `${text.replace(/\s+$/, "")}\n${link}`
}

/** Takes a link back out of the message text (the chip's remove). */
export function withoutLink(text: string, link: string): string {
  return text.split("\n").filter((line) => line.trim() !== link).join("\n").replace(/\n{3,}/g, "\n\n").replace(/^\n+|\n+$/g, "")
}

/** The "Paste a link" form: one field, validated, Add puts the link in the message. */
export function V5LinkForm({ onAdd, onCancel }: { onAdd: (link: string) => void; onCancel: () => void }) {
  const [value, setValue] = useState("")
  const [error, setError] = useState<string | null>(null)
  const field = useRef<HTMLInputElement>(null)
  useEffect(() => {
    const id = requestAnimationFrame(() => field.current?.focus())
    return () => cancelAnimationFrame(id)
  }, [])
  const submit = () => {
    const link = normalizeLink(value)
    if (!link) { setError("Enter a web address, like https://example.com/report."); return }
    onAdd(link)
  }
  return (
    // Not a <form>: in React's tree it sits inside the composer's form, and a
    // submit would bubble there. Enter in the field and Add both submit.
    <div role="group" aria-label="Paste a link" className="flex flex-col gap-2" data-testid="v5-link-form">
      <label htmlFor="v5-link-field" className="text-label font-medium text-foreground">Paste a link</label>
      <Input id="v5-link-field" ref={field} type="text" inputMode="url" autoComplete="off" spellCheck={false} placeholder="https://"
        value={value} aria-invalid={!!error} aria-describedby={error ? "v5-link-error" : undefined}
        onChange={(e) => { setValue(e.target.value); setError(null) }}
        onPaste={(e) => {
          const pasted = e.clipboardData?.getData("text") ?? ""
          const link = normalizeLink(pasted)
          if (link) { e.preventDefault(); onAdd(link) }
        }}
        onKeyDown={(e) => {
          if (e.key === "Escape") { e.preventDefault(); onCancel() }
          if (e.key === "Enter" && !e.nativeEvent.isComposing) { e.preventDefault(); e.stopPropagation(); submit() }
        }} />
      {error && <p id="v5-link-error" role="alert" className="text-label text-destructive">{error}</p>}
      <div className="flex justify-end gap-2">
        <Button type="button" size="sm" variant="ghost" onClick={onCancel} className="coarse:min-h-[44px]">Cancel</Button>
        <Button type="button" size="sm" onClick={submit} className="coarse:min-h-[44px]">Add link</Button>
      </div>
    </div>
  )
}

/** A link the person added, as a chip over the box; remove takes it out of the message. */
export function V5LinkChip({ link, onRemove }: { link: string; onRemove: () => void }) {
  let label = link
  try { const u = new URL(link); label = `${u.hostname}${u.pathname === "/" ? "" : u.pathname}` } catch { /* keep the whole link */ }
  return (
    <span data-testid="v5-link-chip" className="inline-flex max-w-full items-center gap-1 rounded-md bg-muted py-0.5 pl-2 pr-0.5 text-label text-foreground">
      <Link2 className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
      <span className="min-w-0 truncate" title={link}>{label}</span>
      <button type="button" onClick={onRemove} aria-label={`Remove link ${label}`}
        className="inline-flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
        <X className="size-3" aria-hidden="true" />
      </button>
    </span>
  )
}
