"use client"

import { useEffect, useState } from "react"
import { Check, ChevronDown, MessageSquare, Palette, Repeat, Sparkles, X, type LucideIcon } from "lucide-react"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { cn } from "@/lib/utils"

/** localStorage key of the per-browser opt-in for composer modes. */
export const COMPOSER_MODES_PREVIEW_KEY = "crewship.chatV5Modes"

/**
 * PRD C6 (P2): composer modes stay behind their own flag until the backend
 * for them exists (B7). On with `NEXT_PUBLIC_CHAT_V5_MODES=true` at build
 * time, or `?chat_v5_modes=1` in this browser (`=0` clears it). Default off.
 */
export function composerModesEnabled(): boolean {
  if (process.env.NEXT_PUBLIC_CHAT_V5_MODES === "true") return true
  if (typeof window === "undefined") return false
  try {
    const param = new URLSearchParams(window.location.search).get("chat_v5_modes")
    if (param === "1") window.localStorage.setItem(COMPOSER_MODES_PREVIEW_KEY, "1")
    else if (param === "0") window.localStorage.removeItem(COMPOSER_MODES_PREVIEW_KEY)
    return window.localStorage.getItem(COMPOSER_MODES_PREVIEW_KEY) === "1"
  } catch {
    return false
  }
}

/** Read after mount so the static export hydrates the same as the server render. */
export function useComposerModes(): boolean {
  const [on, setOn] = useState(() => process.env.NEXT_PUBLIC_CHAT_V5_MODES === "true")
  useEffect(() => { setOn(composerModesEnabled()) }, [])
  return on
}

export type ComposerMode = "chat" | "routine" | "skill" | "design"

export const COMPOSER_MODES: { id: ComposerMode; label: string; description: string; icon: LucideIcon }[] = [
  { id: "chat", label: "Chat", description: "Talk with the agent", icon: MessageSquare },
  { id: "routine", label: "Create a routine", description: "Turn this into a scheduled routine", icon: Repeat },
  { id: "skill", label: "Teach a skill", description: "Saves the steps to Skills, for the whole crew", icon: Sparkles },
  { id: "design", label: "Use design system", description: "Make it with the workspace design system", icon: Palette },
]

const modeOf = (id: ComposerMode) => COMPOSER_MODES.find((m) => m.id === id) ?? COMPOSER_MODES[0]

/** The footer's mode switch: "Chat ▾" opens the four modes with their descriptions. */
export function V5ModeMenu({ mode, onChange, disabled }: { mode: ComposerMode; onChange: (mode: ComposerMode) => void; disabled?: boolean }) {
  const current = modeOf(mode)
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild disabled={disabled}>
        <button type="button" disabled={disabled} aria-label={`Mode: ${current.label}`} data-testid="v5-mode-button"
          className={cn("inline-flex h-7 items-center gap-1.5 rounded-md px-2 text-label text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-50 coarse:min-h-[44px]",
            mode !== "chat" && "bg-muted text-foreground")}>
          <current.icon className="size-3.5" aria-hidden="true" />
          <span className="max-sm:sr-only">{mode === "chat" ? "Chat" : current.label}</span>
          <ChevronDown className="size-3" aria-hidden="true" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent side="top" align="start" className="w-72 rounded-xl p-1.5">
        {COMPOSER_MODES.map((m) => (
          <DropdownMenuItem key={m.id} onSelect={() => onChange(m.id)} data-testid={`v5-mode-${m.id}`}
            className="items-start gap-2.5 rounded-lg px-2.5 py-2 coarse:min-h-[44px]">
            <m.icon className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <span className="flex min-w-0 flex-1 flex-col">
              <span className="text-body font-medium">{m.label}</span>
              <span className="text-label text-muted-foreground">{m.description}</span>
            </span>
            {m.id === mode && <Check className="mt-0.5 size-4 shrink-0" aria-label="Selected" />}
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

/** A non-chat mode shows as one removable tag over the box. */
export function V5ModeChip({ mode, onClear }: { mode: ComposerMode; onClear: () => void }) {
  if (mode === "chat") return null
  const m = modeOf(mode)
  return (
    <span data-testid="v5-mode-chip" className="inline-flex items-center gap-1.5 self-start rounded-md bg-primary/10 py-0.5 pl-2 pr-0.5 text-label text-primary">
      <m.icon className="size-3.5" aria-hidden="true" />
      {m.label}
      <button type="button" onClick={onClear} aria-label="Back to chat"
        className="inline-flex size-5 items-center justify-center rounded hover:bg-primary/15 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
        <X className="size-3" aria-hidden="true" />
      </button>
    </span>
  )
}
