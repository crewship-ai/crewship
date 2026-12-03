"use client"

import { useId, useState } from "react"
import { Ban, Brain, Check, ChevronDown, CircleSlash, Clock, Globe, FileText, Hand, SquareTerminal, X } from "lucide-react"
import type { ActivityState } from "@/lib/chat-activity"
import { cn } from "@/lib/utils"
import type { ActivityRow } from "./v5-turn-model"

const plural = (n: number) => `${n} ${n === 1 ? "step" : "steps"}`

function RowIcon({ row }: { row: ActivityRow }) {
  const cls = "size-3.5 shrink-0"
  if (row.kind === "thinking") return <Clock className={cls} aria-hidden="true" />
  const stateIcon: Partial<Record<ActivityState, typeof Check>> = { failed: X, denied: Ban, interrupted: CircleSlash, awaiting_approval: Hand }
  const Icon = stateIcon[row.state]
  if (Icon) return <Icon className={cls} aria-hidden="true" />
  if (/^(Read|Reading|Wrote|Writing|Edit)/.test(row.label)) return <FileText className={cls} aria-hidden="true" />
  if (/^(Open|Search)/.test(row.label)) return <Globe className={cls} aria-hidden="true" />
  return <SquareTerminal className={cls} aria-hidden="true" />
}

/** One row: icon, sentence, chevron. The chevron opens what the step read or produced. */
function ActivityItem({ row }: { row: ActivityRow }) {
  const [open, setOpen] = useState(false)
  const detailId = useId()
  const failed = row.state === "failed" || row.state === "denied" || row.state === "interrupted"
  return (
    <li className="min-w-0">
      <button
        type="button"
        disabled={!row.detail}
        aria-expanded={row.detail ? open : undefined}
        aria-controls={row.detail ? detailId : undefined}
        onClick={() => setOpen((v) => !v)}
        className={cn(
          "group/row inline-flex max-w-full items-center gap-2 rounded-md py-1 text-label text-muted-foreground transition-colors coarse:min-h-[44px]",
          row.detail && "hover:text-foreground",
          failed && "text-chip-warn-fg",
        )}
      >
        <RowIcon row={row} />
        <span className="min-w-0 truncate">{row.label}</span>
        {failed && <span className="sr-only">· {row.state}</span>}
        {row.detail && <ChevronDown aria-hidden="true" className={cn("size-3.5 shrink-0 transition-transform motion-reduce:transition-none", open && "rotate-180")} />}
      </button>
      {row.detail && open && (
        <div id={detailId} className="mb-1 ml-5.5 max-h-60 overflow-auto whitespace-pre-wrap break-words rounded-md border bg-muted/40 px-3 py-2 font-mono text-micro text-muted-foreground">
          {row.detail}
        </div>
      )}
    </li>
  )
}

/**
 * The turn's thinking and tool steps (PRD V5), folded into one row: the last
 * step's sentence and the step count. Opening it lists the steps as quiet
 * rows ("Thought for 3 seconds", "Read Loan book.xlsx", "Ran a command"), each
 * with its own chevron. Never a stack of cards in the transcript.
 */
export function V5Activity({ rows, defaultOpen = false }: { rows: ActivityRow[]; defaultOpen?: boolean }) {
  const [open, setOpen] = useState(defaultOpen)
  const listId = useId()
  if (rows.length === 0) return null
  // A single step needs no fold: it is its own row.
  if (rows.length === 1) {
    return <ul className="flex flex-col" data-testid="v5-activity"><ActivityItem row={rows[0]} /></ul>
  }
  // The step running now is the working line's sentence; the fold names the
  // last finished one, so the two never say the same thing twice.
  const finished = rows.filter((r) => r.state !== "running")
  const lead = finished[finished.length - 1]?.label
  const summary = lead ? `${lead} · ${plural(rows.length)}` : plural(rows.length)
  return (
    <div data-testid="v5-activity" className="flex flex-col">
      <button
        type="button"
        aria-expanded={open}
        aria-controls={listId}
        onClick={() => setOpen((v) => !v)}
        className="inline-flex max-w-full items-center gap-2 self-start rounded-md py-1 text-label text-muted-foreground transition-colors hover:text-foreground coarse:min-h-[44px]"
      >
        <Brain className="size-3.5 shrink-0" aria-hidden="true" />
        <span className="min-w-0 truncate">{summary}</span>
        <span className="sr-only">{open ? "Hide steps" : "Show steps"}</span>
        <ChevronDown aria-hidden="true" className={cn("size-3.5 shrink-0 transition-transform motion-reduce:transition-none", open && "rotate-180")} />
      </button>
      {open && (
        <ul id={listId} aria-label="Steps" className="ml-1.5 flex flex-col border-l pl-3">
          {rows.map((row) => <ActivityItem key={row.id} row={row} />)}
        </ul>
      )}
    </div>
  )
}
