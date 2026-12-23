"use client"

import { useId } from "react"
import { Input } from "@/components/ui/input"

export const CODE_MIN = 6
/** The server counts bytes. */
export const codeProblem = (code: string) => { const size = new TextEncoder().encode(code).length; return size > 0 && (size < CODE_MIN || size > 72) ? "An access code has 6 to 72 characters." : "" }
export const daysProblem = (days: string) => /^\d+$/.test(days) && Number(days) >= 1 && Number(days) <= 365 ? "" : "Enter 1 to 365 days."

export function ExpiresIn({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  return <label className="flex items-center gap-2 text-xs">Expires after <Input inputMode="numeric" value={value} onChange={event => onChange(event.target.value.trim())} aria-invalid={Boolean(daysProblem(value)) || undefined} className="h-8 w-16" /> days</label>
}

export function AccessCode({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  const id = useId()
  return <div className="grid gap-1">
    <label htmlFor={id} className="text-xs font-medium">{label}</label>
    <Input id={id} value={value} onChange={event => onChange(event.target.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} aria-describedby={`${id}_says`} className="h-8" />
    <p id={`${id}_says`} className="text-micro text-muted-foreground">Useful when your client uses a shared computer: its browser keeps the link in its history. Tell them the code another way, not in the same e-mail.</p>
  </div>
}
