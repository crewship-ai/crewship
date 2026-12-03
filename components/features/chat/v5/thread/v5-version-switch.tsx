"use client"

import { ChevronLeft, ChevronRight } from "lucide-react"

export interface V5VersionSwitchProps {
  /** 0-based: the version on screen. */
  index: number
  count: number
  onSelect: (index: number) => void
}

const STEP = "inline-flex size-8 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:pointer-events-none disabled:opacity-40 focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:size-[44px]"

/** ‹ 2 / 2 ›: the answer versions of one turn (PRD V8). The newest is last. */
export function V5VersionSwitch({ index, count, onSelect }: V5VersionSwitchProps) {
  if (count < 2) return null
  return (
    <span role="group" aria-label="Answer versions" className="inline-flex items-center" data-testid="v5-version-switch">
      <button type="button" className={STEP} aria-label="Previous version" disabled={index <= 0} onClick={() => onSelect(index - 1)}>
        <ChevronLeft className="size-4" aria-hidden="true" />
      </button>
      <span className="min-w-[2.75rem] text-center text-label text-muted-foreground tabular-nums" aria-live="polite">
        <span className="sr-only">Version </span>{index + 1} / {count}
      </span>
      <button type="button" className={STEP} aria-label="Next version" disabled={index >= count - 1} onClick={() => onSelect(index + 1)}>
        <ChevronRight className="size-4" aria-hidden="true" />
      </button>
    </span>
  )
}
