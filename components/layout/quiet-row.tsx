"use client"

import * as React from "react"

import { cn } from "@/lib/utils"

/** The state a quiet row's dot shows. The dot is the row's only colour (rule 5). */
export type QuietTone = "neutral" | "attention" | "running" | "bad" | "good"

const DOT: Record<QuietTone, string> = {
  neutral: "bg-muted-foreground-soft",
  attention: "bg-warn",
  running: "bg-primary agent-active-dot motion-reduce:[animation:none]",
  bad: "bg-destructive",
  good: "bg-success",
}

const TONE_WORD: Record<QuietTone, string> = {
  neutral: "",
  attention: "Needs attention",
  running: "Running",
  bad: "Problem",
  good: "Done",
}

/**
 * A quiet row (Harbor 4, rule 4): dot · title · short reason · who · time on
 * one line, and the detail opens UNDER the row, never in a side peek. The
 * main action belongs in that detail (rule 6), so most work is one click to
 * open and one to act.
 *
 * Controlled: the list decides which row is open (usually one at a time, see
 * `useQuietOpen`). The row is a disclosure button (`aria-expanded`), its
 * detail a region named by the title.
 */
export function QuietRow({
  id,
  tone = "neutral",
  title,
  reason,
  who,
  time,
  aside,
  select,
  open = false,
  onToggle,
  children,
  className,
  label,
}: {
  /** Stable id; names the detail region. */
  id: string
  /** The detail region's name when `title` is not plain text (a logo beside the name). */
  label?: string
  tone?: QuietTone
  title: React.ReactNode
  reason?: React.ReactNode
  who?: React.ReactNode
  time?: React.ReactNode
  /** A small mark before `who` (a strip of last runs); hidden on a phone. */
  aside?: React.ReactNode
  /** Selection: a checkbox left of the row, shown on hover/focus or once anything is selected. */
  select?: { checked: boolean; shown: boolean; label: string; onToggle: (range: boolean) => void }
  open?: boolean
  onToggle?: () => void
  /** The detail under the row: summary, facts and the main action. */
  children?: React.ReactNode
  className?: string
}) {
  const detailId = `quiet-${id}-detail`
  const titleId = `quiet-${id}-title`
  // The region is named by `label`, a plain-text title, or else by the title's own text.
  const regionLabel = label ?? (typeof title === "string" ? title : undefined)
  const expandable = children != null
  const word = TONE_WORD[tone]
  return (
    <div data-slot="quiet-row" data-open={open ? "true" : undefined} className={cn(select && "group/qrow relative", className)}>
      {select && (
        <input
          type="checkbox"
          aria-label={select.label}
          checked={select.checked}
          onChange={() => {}}
          onClick={(e) => select.onToggle(e.shiftKey)}
          data-slot="quiet-row-select"
          className={cn(
            "absolute left-2 top-[0.7rem] z-10 size-3.5 cursor-pointer accent-primary coarse:top-3.5",
            !select.shown && "opacity-0 focus-visible:opacity-100 group-hover/qrow:opacity-100 coarse:opacity-100",
          )}
        />
      )}
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={expandable ? open : undefined}
        aria-controls={expandable && open ? detailId : undefined}
        className={cn(
          "kit-tap flex w-full min-w-0 items-center gap-2.5 px-3 py-2 text-left text-body transition-colors hover:bg-foreground/[0.03] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring coarse:min-h-[44px]",
          open && "bg-foreground/[0.03]",
          select && "pl-7",
        )}
      >
        <span aria-hidden className={cn("size-2 shrink-0 rounded-full", DOT[tone])} />
        {word && <span className="sr-only">{word}: </span>}
        <span id={titleId} className="min-w-0 shrink truncate font-medium text-foreground">{title}</span>
        {reason != null && <span className="min-w-0 flex-1 truncate text-label text-muted-foreground">{reason}</span>}
        {reason == null && <span className="flex-1" />}
        {aside != null && <span className="hidden shrink-0 md:inline-flex">{aside}</span>}
        {who != null && <span className="hidden shrink-0 truncate text-label text-muted-foreground sm:inline max-w-[12rem]">{who}</span>}
        {time != null && <span className="shrink-0 whitespace-nowrap text-label tabular-nums text-muted-foreground-soft">{time}</span>}
      </button>
      {expandable && open && (
        <div id={detailId} role="region" aria-label={regionLabel} aria-labelledby={regionLabel ? undefined : titleId} data-slot="quiet-row-detail" className="px-3 pb-3 pl-[1.85rem]">
          {children}
        </div>
      )}
    </div>
  )
}

/** One open row at a time: `open(id)` toggles it, `isOpen(id)` reads it. */
export function useQuietOpen(initial: string | null = null) {
  const [openId, setOpenId] = React.useState<string | null>(initial)
  const toggle = React.useCallback((id: string) => setOpenId((current) => (current === id ? null : id)), [])
  return { openId, setOpenId, toggle, isOpen: (id: string) => openId === id }
}

/** The frame a list of quiet rows sits in: one bordered card, rows divided by lines. */
export function QuietList({ label, className, children }: { label: string; className?: string; children: React.ReactNode }) {
  return (
    <div role="list" aria-label={label} data-slot="quiet-list" className={cn("overflow-hidden rounded-lg border border-border bg-card [&>[role=listitem]:not(:last-child)]:border-b [&>[role=listitem]]:border-border", className)}>
      {React.Children.map(children, (child) => (child == null || child === false ? null : <div role="listitem">{child}</div>))}
    </div>
  )
}
