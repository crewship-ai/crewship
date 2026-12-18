"use client"

import { useState } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { AlertTriangle, Play, X as XIcon } from "lucide-react"
import { toast } from "@/lib/toast"
import { apiFetch } from "@/lib/api-fetch"
import type { Pipeline } from "@/hooks/use-pipelines"
import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { RoutineRunInputsDialog } from "@/components/features/routines/routine-run-inputs-dialog"
import { routineInputSpecs, type RoutineInputSpec } from "@/lib/routine-inputs"
import { routineTimeZone } from "@/lib/routine-time"
import { runDisabledReason } from "@/lib/routine-governance"
import { dayLabel, routineHref, runHref, type CalendarItem } from "@/lib/calendar/model"

export interface CalendarPermissions {
  /** May start a routine (Run now, a one-time start). */
  run: boolean
  /** MANAGER+: cancel a one-time start, decide on a waiting run. */
  author: boolean
}

const clockIn = (d: Date, timeZone: string) =>
  d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit", timeZone })

/** Where the date lives, in words — never a table or column name. */
export function comesFrom(item: CalendarItem): string {
  if (item.kind === "planned") return `Repeating schedule of ${item.title}${item.timezone ? ` · ${item.timezone}` : ""}`
  if (item.kind === "pending") return `One-time start of ${item.title}`
  return `A run of ${item.title}`
}

const keepsNoCopy = (item: CalendarItem) =>
  item.kind === "planned"
    ? "This date lives on the routine's schedule. The calendar keeps no copy."
    : item.kind === "pending"
      ? "This date lives on the one-time start. The calendar keeps no copy."
      : "This is a recorded run. The calendar keeps no copy."

/** "Today · 08:00 · Europe/Prague" — the item's place in time, in the viewer's zone. */
export const whenOf = (item: CalendarItem) => `${dayLabel(item.day)} · ${item.time ?? "all day"} · ${routineTimeZone()}`

/**
 * Run now and Cancel start for calendar items (Harbor 4: the actions live in
 * the item's detail, in place). The dialogs belong to the page, not to the
 * popover or row that asked for them, so closing the detail never closes a
 * dialog half way.
 */
export function useCalendarItemActions({
  workspaceId,
  routines,
  onChanged,
  onDone,
}: {
  workspaceId: string
  routines: Pipeline[]
  onChanged: () => void
  /** The item's detail should close (a run started, a start was cancelled). */
  onDone: () => void
}) {
  const router = useRouter()
  const base = `/api/v1/workspaces/${encodeURIComponent(workspaceId)}`
  const [cancelItem, setCancelItem] = useState<CalendarItem | null>(null)
  const [run, setRun] = useState<{
    item: CalendarItem
    specs: RoutineInputSpec[] | null
    definition?: Record<string, unknown> | null
    error?: string | null
    busy?: boolean
  } | null>(null)

  const runNow = async (item: CalendarItem) => {
    setRun({ item, specs: null })
    try {
      const res = await apiFetch(`${base}/pipelines/${encodeURIComponent(item.slug)}`)
      if (!res.ok) throw new Error("Could not load this routine's inputs.")
      const recipe = await res.json()
      setRun({ item, specs: routineInputSpecs(recipe.definition), definition: recipe.definition })
    } catch (e) {
      setRun(null)
      toast.error(e instanceof Error ? e.message : "Could not load this routine's inputs.")
    }
  }
  const startRun = async (inputs: Record<string, unknown>) => {
    if (!run) return
    const { item } = run
    setRun((r) => r && { ...r, busy: true, error: null })
    try {
      const res = await apiFetch(`${base}/pipelines/${encodeURIComponent(item.slug)}/run`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Prefer: "respond-async", "Idempotency-Key": crypto.randomUUID() },
        body: JSON.stringify({ inputs }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok || typeof data.run_id !== "string") throw new Error(data.error || data.detail || "Could not start the routine.")
      setRun(null)
      onDone()
      toast.success(`${item.title} started`)
      router.push(runHref(item.slug, data.run_id))
    } catch (e) {
      setRun((r) => r && { ...r, busy: false, error: e instanceof Error ? e.message : String(e) })
    }
  }
  const cancelStart = async () => {
    const item = cancelItem
    if (!item) return
    const res = await apiFetch(`${base}/pipelines/pending/${encodeURIComponent(item.entry.id)}/cancel`, { method: "POST" })
    if (!res.ok) {
      toast.error("Could not cancel; the run may already have started.")
      return
    }
    toast.success("Start cancelled · the calendar follows")
    onDone()
    onChanged()
  }

  const dialogs = (
    <>
      {cancelItem && (
        <ConfirmDialog
          open
          onOpenChange={(open) => !open && setCancelItem(null)}
          title="Cancel this start?"
          description={`${cancelItem.title} will not start ${dayLabel(cancelItem.day).toLowerCase() === "today" ? "today" : `on ${dayLabel(cancelItem.day)}`} at ${cancelItem.time}.`}
          consequences={[
            { tone: "lost", text: "The one-time start is removed from the calendar and the routine's Plan." },
            { tone: "kept", text: "The routine, its schedules and its runs stay as they are." },
          ]}
          confirmLabel="Cancel start"
          cancelLabel="Keep it"
          destructive
          onConfirm={cancelStart}
        />
      )}
      {run && run.specs !== null && (
        <RoutineRunInputsDialog
          inputs={run.specs}
          definition={run.definition}
          routineName={run.item.title}
          headVersion={routines.find((r) => r.slug === run.item.slug)?.head_version}
          submitting={run.busy}
          error={run.error}
          onCancel={() => setRun(null)}
          onRun={startRun}
        />
      )}
    </>
  )
  return { runNow, askCancel: setCancelItem, dialogs }
}

/**
 * What a calendar item is, why the viewer sees it, where it comes from, and
 * its actions (CAL-PEEK, Harbor 4): it opens in place — a popover on the
 * week, month and agents grids, under the row in the agenda — never as a
 * side peek. The main action is here, so a run is one click from the date:
 * Open run (Decide) or Open routine, Run now, Cancel start.
 *
 * `heading` names the item and its time; the agenda leaves it out, because
 * its row and day header already say both (rule 1).
 */
export function CalendarItemDetail({
  item,
  routines,
  permissions,
  heading = true,
  onRunNow,
  onCancelStart,
}: {
  item: CalendarItem
  routines: Pipeline[]
  permissions: CalendarPermissions
  heading?: boolean
  onRunNow: (item: CalendarItem) => void
  onCancelStart: (item: CalendarItem) => void
}) {
  const routine = routines.find((r) => r.slug === item.slug)
  const localZone = routineTimeZone()
  const otherZone = item.timezone && item.timezone !== localZone && item.time ? `${clockIn(item.at, item.timezone)} ${item.timezone} · ${item.time} your time` : null
  const runBlocked = runDisabledReason(routine?.status)
  const isRun = item.kind === "run"

  return (
    <div className="space-y-2.5 text-body" data-testid="calendar-item-detail">
      {heading && (
        <header className="min-w-0">
          <h3 className="truncate text-body font-semibold text-foreground">{item.title}</h3>
          <p className="font-mono text-label text-muted-foreground">{whenOf(item)}</p>
        </header>
      )}
      {/* Under an agenda row the row's reason already says what it is. */}
      {heading && <p className="text-muted-foreground">{item.subtitle}</p>}
      {otherZone && <p className="font-mono text-label text-muted-foreground">{otherZone}</p>}
      {item.status === "bad" && (
        <div className="flex items-start gap-2 rounded-md border border-destructive/30 bg-chip-danger-bg px-3 py-2 text-chip-danger-fg">
          <AlertTriangle className="mt-0.5 size-3.5 shrink-0" aria-hidden />
          <span>
            <b className="block">At risk</b>
            This run could not finish. Open it to see why.
          </span>
        </div>
      )}
      <dl className="grid grid-cols-[minmax(0,7rem)_minmax(0,1fr)] gap-x-3 gap-y-1.5 text-label">
        <dt className="text-muted-foreground">Done by</dt>
        <dd>{item.agents.length ? item.agents.map((a) => a.name).join(", ") : <span className="text-muted-foreground">No agent</span>}</dd>
        <dt className="text-muted-foreground">Why you see it</dt>
        <dd>{item.mine ? "You published this routine" : "Workspace view"}</dd>
        <dt className="text-muted-foreground">Comes from</dt>
        <dd>{comesFrom(item)}</dd>
      </dl>
      <p className="text-label text-muted-foreground-soft">{keepsNoCopy(item)}</p>
      <div className="flex flex-wrap items-center gap-2 pt-0.5">
        {isRun ? (
          <Button asChild size="sm">
            <Link href={runHref(item.slug, item.entry.id)}>{item.status === "wait" && permissions.author ? "Decide" : "Open run"}</Link>
          </Button>
        ) : (
          <Button asChild size="sm">
            <Link href={routineHref(item.slug)}>Open routine</Link>
          </Button>
        )}
        {item.kind !== "pending" && permissions.run && (
          <Button size="sm" variant="outline" onClick={() => onRunNow(item)} disabled={!!runBlocked} title={runBlocked ?? undefined}>
            <Play className="size-3.5" aria-hidden />
            {isRun ? "Run again" : "Run now"}
          </Button>
        )}
        {item.kind === "pending" && permissions.author && (
          <Button size="sm" variant="outline" onClick={() => onCancelStart(item)}>
            <XIcon className="size-3.5" aria-hidden />
            Cancel start
          </Button>
        )}
        {isRun && (
          <Button asChild size="sm" variant="ghost">
            <Link href={routineHref(item.slug)}>Open routine</Link>
          </Button>
        )}
      </div>
    </div>
  )
}
