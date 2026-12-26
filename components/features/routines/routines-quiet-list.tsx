"use client"

import * as React from "react"
import Link from "next/link"
import { FolderInput, Hand, KeyRound, List, Pause, PenLine, Play, Workflow, X } from "lucide-react"

import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { toast } from "@/lib/toast"
import { PageEmpty, PageError, PageLoading } from "@/components/layout/page-state"
import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { isAwaitingApproval } from "@/hooks/use-active-routine-runs"
import type { PipelineRun } from "@/hooks/use-pipeline-runs"
import type { Pipeline } from "@/hooks/use-pipelines"
import { isCostShown } from "@/lib/cost-visibility"
import type { RoutineDraftListEntry } from "@/lib/routine-drafts"
import { runBarTone } from "@/lib/routine-page"
import { ROUTINE_TRIGGER_KINDS, folderPath, type PanelFolder, type RoutinePanelIndex } from "@/lib/routine-panel-index"
import { cn } from "@/lib/utils"
import { formatStepDuration } from "./routine-cost-format"

// Harbor 4 Routines (prototype v93 routines.js, revisions 81–82c): ONE quiet
// list of every routine instead of a dashboard of cards. Needs you, Running
// now and the rest are groups of the same list; the panel's views and folders
// only filter it. A row opens its detail under the row: what it does, the one
// problem with its one action, the key facts, the last four runs and the way
// into the routine. Colour lives only on the dots (rule 5).

export type RoutineListFilter = "overview" | "needs" | "live"

/** What needs a person about one routine, in the words of its row. */
export interface RoutineNeed {
  tone: QuietTone
  reason: string
  /** The run waiting on a decision, when that is the need. */
  runId?: string
  kind: "waiting" | "proposed" | "failed" | "disabled"
}

const CREDENTIAL = /credential|unauthori[sz]ed|\b401\b|\b403\b|token|api key|forbidden/i

/** The need of one routine: a waiting run first, then a proposal, a failed last run, a turned-off routine. */
export function routineNeed(routine: Pipeline, active: readonly PipelineRun[]): RoutineNeed | null {
  const waiting = active.find((r) => r.pipeline_slug === routine.slug && isAwaitingApproval(r.status))
  if (waiting) return { tone: "attention", reason: "waits for your approval", runId: waiting.id, kind: "waiting" }
  if (routine.status === "proposed") return { tone: "attention", reason: "proposed · a Manager must approve", kind: "proposed" }
  if (routine.status === "disabled") return { tone: "neutral", reason: "turned off", kind: "disabled" }
  if (routine.last_invocation_status?.toLowerCase() === "failed" || routine.last_run_outcome === "FAILED")
    return { tone: "bad", reason: "could not finish", kind: "failed" }
  return null
}

const BAR: Record<string, string> = {
  ok: "bg-success/75",
  bad: "bg-destructive",
  warn: "bg-warn",
  info: "bg-primary",
  mut: "bg-muted-foreground/40",
}

/** The last 12 runs, oldest first, as a strip of small bars (the only colour besides the dot). */
export function RunStrip({ runs, loading, failed }: { runs: readonly PipelineRun[]; loading?: boolean; failed?: boolean }) {
  if (runs.length === 0 && loading) return <span className="w-[86px] whitespace-nowrap text-right text-label text-muted-foreground-soft">Loading…</span>
  if (runs.length === 0 && failed) return <span className="w-[86px] whitespace-nowrap text-right text-label text-muted-foreground-soft">Not loaded</span>
  if (runs.length === 0) return <span className="w-[86px] whitespace-nowrap text-right text-label text-muted-foreground-soft">No runs yet</span>
  const last = runs.slice(0, 12).reverse()
  return (
    <span className="flex h-4 w-[86px] items-end justify-end gap-0.5" role="img" aria-label={`Last ${last.length} runs`} data-testid="routine-run-strip">
      {last.map((r) => {
        const t = runBarTone(r)
        return <i key={r.id} title={t.label} className={cn("w-1.5 rounded-xs", BAR[t.tone], r.outcome === "NO_CHANGE" ? "h-[55%]" : "h-full")} />
      })}
    </span>
  )
}

/** A run's short id for people: "run_cmxl13b7…" reads "cmxl13b7". */
export function shortRunId(id: string): string {
  return id.replace(/^run[_-]/, "").slice(0, 8)
}

/** "today 09:30" · "Thu 09:30" · "18 Dec" */
export function shortWhen(iso: string | null | undefined, now = new Date()): string {
  if (!iso) return ""
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ""
  const time = d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })
  const sameDay = d.toDateString() === now.toDateString()
  if (sameDay) return `today ${time}`
  const days = Math.abs(d.getTime() - now.getTime()) / 86_400_000
  if (days < 6) return `${d.toLocaleDateString("en-GB", { weekday: "short" })} ${time}`
  return d.toLocaleDateString("en-GB", { day: "numeric", month: "short" })
}

function runTone(r: { status: string; outcome?: string }): QuietTone {
  const t = runBarTone(r).tone
  return t === "bad" ? "bad" : t === "warn" ? "attention" : t === "info" ? "running" : t === "ok" ? "good" : "neutral"
}

const TRIGGER_WORD: Record<string, string> = { manual: "By hand", schedule: "Schedule", webhook: "Webhook", issue: "Issue", call_pipeline: "Another routine" }

export interface RoutinesQuietListProps {
  /** The routines after search, panel filters and the folder. */
  routines: Pipeline[]
  filter: RoutineListFilter
  /** The newest runs of the workspace (history plus live). */
  runs: PipelineRun[]
  active: PipelineRun[]
  /** The runs could not be read: a row without any says so instead of "No runs yet". */
  runsFailed?: boolean
  /** The runs were not answered yet: a row without any says "Loading…". */
  runsLoading?: boolean
  index: RoutinePanelIndex
  crewName: (id?: string) => string | undefined
  folderName: (id?: string) => string | undefined
  /** This month's spend, when the role may see it. */
  spend?: { spent?: number; budget?: number; month?: string } | null
  loading?: boolean
  error?: string | null
  onRetry?: () => void
  onNew?: () => void
  onOpenRoutine: (slug: string, tab?: "steps") => void
  onOpenRun: (slug: string, runId: string) => void
  onRunNow?: (slug: string) => void
  onApprove?: (runId: string) => Promise<boolean> | void
  /** Select several (PNL-03, moved from the panel into the list): absent when the role may not act. */
  bulk?: {
    canTurnOff: boolean
    onRunNow: (slugs: string[]) => Promise<void> | void
    onTurnOff: (slugs: string[]) => Promise<void> | void
  }
  /** Folders a routine can be moved to; `onMove` absent below Manager. */
  folders?: { list: PanelFolder[]; /** The folders could not be read. */ failed?: boolean; onMove?: (slugs: string[], folderId: string | null) => Promise<string | null> }
}

/** "Move to folder…": the folders by path, then No folder. Resolves the move and says how it went. */
export function MoveToFolderMenu({
  folders,
  slugs,
  current,
  onMoved,
  size = "sm",
  variant = "ghost",
}: {
  folders: NonNullable<RoutinesQuietListProps["folders"]>
  slugs: string[]
  /** The folder the routine is in now (single routine), to leave it out. */
  current?: string
  onMoved?: () => void
  size?: "sm" | "xs"
  variant?: "ghost" | "outline"
}) {
  const byId = new Map(folders.list.map((f) => [f.id, f]))
  const move = async (folderId: string | null) => {
    const message = await folders.onMove?.(slugs, folderId)
    if (message) toast.error(slugs.length === 1 ? "Could not move the routine" : "Could not move the routines", { description: message })
    else {
      toast.success(folderId ? `Moved to ${byId.get(folderId)?.name ?? "the folder"}` : "Taken out of the folder")
      onMoved?.()
    }
  }
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button size={size} variant={variant} disabled={!slugs.length}>
          <FolderInput className="size-3.5" aria-hidden />
          Move to folder…
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-56">
        <DropdownMenuLabel>Move to folder</DropdownMenuLabel>
        {folders.list.length === 0 && (
          <DropdownMenuItem disabled>{folders.failed ? "Folders could not be loaded · Retry is in the panel" : "No folders yet · New folder is in the panel"}</DropdownMenuItem>
        )}
        {[...folders.list]
          .sort((a, b) => folderPath(byId, a.id).localeCompare(folderPath(byId, b.id)))
          .filter((f) => f.id !== current)
          .map((f) => (
            <DropdownMenuItem key={f.id} onSelect={() => void move(f.id)}>
              {folderPath(byId, f.id)}
            </DropdownMenuItem>
          ))}
        {(current || slugs.length > 1) && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={() => void move(null)}>No folder</DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

/** The routines root: summary line, then Needs you / Running now / Running on their own. */
export function RoutinesQuietList(props: RoutinesQuietListProps) {
  const { routines, filter, runs, active } = props
  const { toggle, isOpen } = useQuietOpen()
  const [picked, setPicked] = React.useState<Set<string>>(() => new Set())
  const anchor = React.useRef<string | null>(null)
  const [confirmOff, setConfirmOff] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const clearPicked = React.useCallback(() => {
    setPicked(new Set())
    anchor.current = null
  }, [])
  // Esc clears the selection first (before the layout's Esc clears filters).
  React.useEffect(() => {
    if (picked.size === 0) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || document.querySelector('[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]')) return
      e.preventDefault()
      e.stopImmediatePropagation()
      clearPicked()
    }
    window.addEventListener("keydown", onKey, true)
    return () => window.removeEventListener("keydown", onKey, true)
  }, [picked.size, clearPicked])
  // A routine that left the list (a filter, a move) leaves the selection too.
  const listedSlugs = routines.map((r) => r.slug).join(",")
  React.useEffect(() => {
    const here = new Set(listedSlugs.split(","))
    setPicked((cur) => (Array.from(cur).every((s) => here.has(s)) ? cur : new Set(Array.from(cur).filter((s) => here.has(s)))))
  }, [listedSlugs])
  const runsBySlug = React.useMemo(() => {
    const m = new Map<string, PipelineRun[]>()
    for (const r of runs) {
      const l = m.get(r.pipeline_slug) ?? []
      l.push(r)
      m.set(r.pipeline_slug, l)
    }
    for (const l of m.values()) l.sort((a, b) => Date.parse(b.started_at) - Date.parse(a.started_at))
    return m
  }, [runs])
  const liveSlugs = new Set(active.filter((r) => !isAwaitingApproval(r.status)).map((r) => r.pipeline_slug))
  const needs = new Map<string, RoutineNeed>()
  for (const r of routines) {
    const n = routineNeed(r, active)
    if (n) needs.set(r.slug, n)
  }
  const need = routines.filter((r) => needs.has(r.slug))
  const live = routines.filter((r) => !needs.has(r.slug) && liveSlugs.has(r.slug))
  const rest = routines.filter((r) => !needs.has(r.slug) && !liveSlugs.has(r.slug))
  const groups = (
    [
      ["needs", "Needs you", need],
      ["live", "Running now", live],
      ["rest", "Running on their own", rest],
    ] as const
  ).filter(([id, , list]) => list.length > 0 && (filter === "overview" || filter === id))
  const order = groups.flatMap(([, , list]) => list.map((r) => r.slug))
  const pick = (slug: string, range: boolean) => {
    setPicked((cur) => {
      const next = new Set(cur)
      if (range && anchor.current && order.includes(anchor.current)) {
        const [a, b] = [order.indexOf(anchor.current), order.indexOf(slug)].sort((x, y) => x - y)
        for (const s of order.slice(a, b + 1)) next.add(s)
      } else if (next.has(slug)) next.delete(slug)
      else next.add(slug)
      return next
    })
    anchor.current = slug
  }
  const pickedSlugs = order.filter((s) => picked.has(s))
  const runBulk = async (action: () => Promise<void> | void) => {
    setBusy(true)
    try {
      await action()
      clearPicked()
    } finally {
      setBusy(false)
    }
  }

  const nextRuns = routines.map((r) => props.index.nextRun.get(r.slug)).filter((x): x is string => !!x).sort()
  const month = props.spend?.month ? new Date(`${props.spend.month}-01T12:00:00Z`).toLocaleString("en-GB", { month: "long" }) : null
  const spendText =
    props.spend && isCostShown(props.spend.spent)
      ? `$${props.spend.spent!.toFixed(2)}${props.spend.budget ? ` of $${props.spend.budget.toFixed(0)}` : ""}${month ? ` in ${month}` : " this month"}`
      : null

  if (props.error && routines.length === 0)
    return <PageError title="Routines could not load" description="Try again in a moment." onRetry={props.onRetry} />
  if (props.loading && routines.length === 0) return <PageLoading />
  if (routines.length === 0)
    return filter === "needs" ? (
      <PageEmpty icon={Hand} title="Nothing needs you" description="No decision is waiting, nothing is up for review and every routine finished its last run." />
    ) : filter === "live" ? (
      <PageEmpty icon={Play} title="Nothing is running" description="Runs show here while they work." />
    ) : (
      <PageEmpty
        icon={Workflow}
        title="No routines here"
        description="Describe a job once; a crew runs it on a schedule or a trigger."
        primary={props.onNew ? { label: "New routine", onClick: props.onNew } : undefined}
        cli="crewship routine init"
      />
    )

  return (
    <div className="flex flex-col gap-3" data-testid="routines-quiet-list">
      <p className="text-label text-muted-foreground" data-testid="routines-summary">
        {[
          `${routines.length} ${routines.length === 1 ? "routine" : "routines"}`,
          need.length > 0 ? (
            <b key="need" className="font-medium text-warn">
              {need.length} need you
            </b>
          ) : null,
          live.length > 0 ? `${live.length} running` : null,
          nextRuns[0] ? `next run ${shortWhen(nextRuns[0])}` : null,
          spendText,
        ]
          .filter(Boolean)
          .map((part, i) => (
            <React.Fragment key={i}>
              {i > 0 && " · "}
              {part}
            </React.Fragment>
          ))}
        {/* Harbor 4 (routines.js): the dates themselves live in Calendar, one click away. */}
        <Link href="/calendar?view=agenda" className="ml-2 font-medium text-primary-hover hover:underline" data-testid="routines-calendar-link">
          Next 24 hours in Calendar ›
        </Link>
      </p>
      {props.bulk && pickedSlugs.length > 0 && (
        <div role="toolbar" aria-label="Selected routines" data-testid="routines-selection-bar" className="sticky top-0 z-20 flex flex-wrap items-center gap-1.5 rounded-lg border border-border bg-card px-3 py-1.5 text-label">
          <span className="mr-1 font-medium text-foreground">{pickedSlugs.length} selected</span>
          <Button
            size="sm"
            variant="ghost"
            disabled={busy}
            title="Starts the selected routines that need no answer; a routine with a required input is skipped"
            onClick={() => void runBulk(() => props.bulk!.onRunNow(pickedSlugs))}
          >
            <Play className="size-3.5" aria-hidden />
            Run now
          </Button>
          {props.bulk.canTurnOff && (
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => setConfirmOff(true)}>
              <Pause className="size-3.5" aria-hidden />
              Turn off
            </Button>
          )}
          {props.folders?.onMove && <MoveToFolderMenu folders={props.folders} slugs={pickedSlugs} onMoved={clearPicked} />}
          <span className="flex-1" />
          <Button size="sm" variant="ghost" onClick={clearPicked} title="Clear the selection (Esc)">
            <X className="size-3.5" aria-hidden />
            Clear
          </Button>
        </div>
      )}
      {props.bulk && (
        <ConfirmDialog
          open={confirmOff}
          onOpenChange={setConfirmOff}
          title={`Turn off ${pickedSlugs.length} ${pickedSlugs.length === 1 ? "routine" : "routines"}?`}
          description="They cannot run until each is turned on again."
          consequences={[
            { tone: "lost", text: "Schedules, webhooks and the Run button stop starting them." },
            { tone: "kept", text: "Their runs, versions and settings stay." },
          ]}
          confirmLabel="Turn off"
          destructive
          onConfirm={async () => {
            await runBulk(() => props.bulk!.onTurnOff(pickedSlugs))
          }}
        />
      )}
      {groups.length === 0 ? (
        <p className="px-1 py-6 text-center text-label text-muted-foreground-soft">Nothing here.</p>
      ) : (
        groups.map(([id, label, list]) => (
          <section key={id} aria-label={label} className="flex flex-col gap-1.5">
            <h2 className="flex items-center gap-1.5 px-1 text-micro font-semibold uppercase tracking-wider text-muted-foreground">
              {label}
              <span className="tabular-nums text-muted-foreground-soft">{list.length}</span>
            </h2>
            <QuietList label={label}>
              {list.map((r) => {
                const n = needs.get(r.slug)
                const rr = runsBySlug.get(r.slug) ?? []
                const running = liveSlugs.has(r.slug)
                const lastTone: QuietTone = n ? n.tone : running ? "running" : rr[0] ? runTone(rr[0]) : "neutral"
                const next = props.index.nextRun.get(r.slug)
                // The crew is already in the reason; "who" is the agent when the list knows it.
                const who = r.author_agent_name || undefined
                return (
                  <QuietRow
                    key={r.slug}
                    id={`routine-${r.slug}`}
                    tone={lastTone}
                    title={r.name || r.slug}
                    reason={
                      <>
                        {r.draft && <span className="mr-1.5 rounded border border-border px-1 text-micro">draft</span>}
                        {n && <span className={cn("mr-1.5", n.tone === "bad" ? "text-destructive" : n.tone === "attention" && "text-warn")}>· {n.reason}</span>}
                        {!n && running && <span className="mr-1.5">· running now</span>}
                        {[props.crewName(r.author_crew_id), props.folderName(r.folder_id)].filter(Boolean).join(" · ")}
                      </>
                    }
                    aside={<RunStrip runs={rr} loading={props.runsLoading} failed={props.runsFailed} />}
                    who={who}
                    time={<span className="inline-block w-[88px] text-right">{r.status === "disabled" ? "off" : next ? shortWhen(next) : "—"}</span>}
                    open={isOpen(r.slug)}
                    onToggle={() => toggle(r.slug)}
                    select={
                      props.bulk
                        ? { checked: picked.has(r.slug), shown: picked.size > 0, label: `Select ${r.name || r.slug}`, onToggle: (range) => pick(r.slug, range) }
                        : undefined
                    }
                  >
                    <RoutineRowDetail {...props} routine={r} need={n ?? null} runs={rr} running={running} />
                  </QuietRow>
                )
              })}
            </QuietList>
          </section>
        ))
      )}
    </div>
  )
}

function RoutineRowDetail({
  routine,
  need,
  runs,
  running,
  index,
  crewName,
  folderName,
  onOpenRoutine,
  onOpenRun,
  onRunNow,
  onApprove,
  folders,
}: RoutinesQuietListProps & { routine: Pipeline; need: RoutineNeed | null; runs: PipelineRun[]; running: boolean }) {
  const [approving, setApproving] = React.useState(false)
  const last = runs[0]
  const credential = need?.kind === "failed" && !!last?.error_message && CREDENTIAL.test(last.error_message)
  const triggers = index.triggers.get(routine.slug) ?? []
  const next = index.nextRun.get(routine.slug)
  const spent = index.spend.get(routine.slug)
  const completed = runs.slice(0, 20).filter((r) => runBarTone(r).tone === "ok").length
  const liveRun = running ? runs.find((r) => r.status === "running" || r.status === "queued") : undefined
  const problem =
    need?.kind === "waiting"
      ? { title: `${routine.name} waits for your approval`, text: "A run is paused until a person approves its result." }
      : need?.kind === "proposed"
        ? { title: `${routine.name} is proposed`, text: "A Manager reviews and approves it before it can run. The person who proposed it cannot approve it." }
        : need?.kind === "failed"
          ? { title: `${routine.name} could not finish`, text: last?.error_message || "The last run stopped before the end. Open it to see where." }
          : need?.kind === "disabled"
            ? { title: `${routine.name} is turned off`, text: "Schedules, webhooks and the Run button do not start it. Its runs and settings stay." }
            : null

  const primary =
    need?.kind === "waiting" && need.runId ? (
      <>
        {onApprove && (
          <Button
            size="sm"
            disabled={approving}
            aria-busy={approving || undefined}
            onClick={async () => {
              if (approving) return
              setApproving(true)
              try {
                await onApprove(need.runId!)
              } finally {
                setApproving(false)
              }
            }}
          >
            {approving ? "Approving…" : "Approve"}
          </Button>
        )}
        <Button size="sm" variant="outline" onClick={() => onOpenRun(routine.slug, need.runId!)}>
          Open run
        </Button>
      </>
    ) : need?.kind === "proposed" ? (
      <Button size="sm" onClick={() => onOpenRoutine(routine.slug)}>
        Review and approve
      </Button>
    ) : need?.kind === "failed" ? (
      <>
        {credential && (
          <Button size="sm" asChild>
            <Link href="/credentials">
              <KeyRound className="size-3.5" aria-hidden />
              Fix credential
            </Link>
          </Button>
        )}
        {last && (
          <Button size="sm" variant={credential ? "outline" : "default"} onClick={() => onOpenRun(routine.slug, last.id)}>
            Open last run
          </Button>
        )}
      </>
    ) : need?.kind === "disabled" ? (
      <Button size="sm" onClick={() => onOpenRoutine(routine.slug)}>
        Turn back on…
      </Button>
    ) : liveRun ? (
      <Button size="sm" onClick={() => onOpenRun(routine.slug, liveRun.id)}>
        Open run
      </Button>
    ) : onRunNow && routine.status !== "disabled" && (routine.head_version ?? 1) > 0 ? (
      <Button size="sm" onClick={() => onRunNow(routine.slug)}>
        <Play className="size-3.5" aria-hidden />
        Run now
      </Button>
    ) : null

  return (
    <div className="flex flex-col gap-3 pt-1" data-testid="routine-row-detail">
      {routine.description && <p className="max-w-prose text-body text-foreground/85">{routine.description}</p>}
      {problem && (
        <div
          className={cn(
            "max-w-[780px] rounded-lg border px-3 py-2",
            need?.tone === "bad" ? "border-destructive/35 bg-destructive/[0.06]" : need?.tone === "attention" ? "border-warn/40 bg-warn/10" : "border-border bg-card",
          )}
          data-testid="routine-row-problem"
        >
          <b className="block text-body font-medium">{problem.title}</b>
          <span className="text-label text-muted-foreground">{problem.text}</span>
        </div>
      )}
      <dl className="grid max-w-[780px] grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-1 text-label">
        <dt className="text-muted-foreground">Starts</dt>
        <dd>
          {triggers.length ? triggers.map((t) => ROUTINE_TRIGGER_KINDS.find((k) => k.id === t)?.label ?? t).join(" · ") : index.retryTriggers ? null : "Only when someone presses Run"}
          {index.retryTriggers && <p role="alert" className="text-destructive">Some could not be loaded. <button type="button" className="underline" onClick={index.retryTriggers}>Retry</button></p>}
        </dd>
        <dt className="text-muted-foreground">Next run</dt>
        <dd>{next ? shortWhen(next) : index.retryTriggers ? "unknown" : "—"}</dd>
        {(routine.author_agent_name || crewName(routine.author_crew_id)) && (
          <>
            <dt className="text-muted-foreground">Runs as</dt>
            <dd>{[routine.author_agent_name, crewName(routine.author_crew_id) && `${crewName(routine.author_crew_id)} crew`].filter(Boolean).join(" · ")}</dd>
          </>
        )}
        {folderName(routine.folder_id) && (
          <>
            <dt className="text-muted-foreground">Folder</dt>
            <dd>{folderName(routine.folder_id)}</dd>
          </>
        )}
        {runs.length > 0 && (
          <>
            <dt className="text-muted-foreground">Completed</dt>
            <dd>
              {completed} of the last {Math.min(20, runs.length)} runs
            </dd>
          </>
        )}
        {isCostShown(spent) && (
          <>
            <dt className="text-muted-foreground">Cost</dt>
            <dd>${spent!.toFixed(2)} this month</dd>
          </>
        )}
      </dl>
      {runs.length > 0 && (
        <div className="max-w-[900px] overflow-hidden rounded-lg border border-border bg-card" aria-label="Last runs">
          {runs.slice(0, 4).map((r) => {
            const t = runBarTone(r)
            return (
              <button
                key={r.id}
                type="button"
                onClick={() => onOpenRun(routine.slug, r.id)}
                className="kit-tap flex w-full items-center gap-2.5 border-b border-border px-3 py-1.5 text-left text-label last:border-b-0 hover:bg-foreground/[0.03] coarse:min-h-[44px]"
              >
                <span aria-hidden className={cn("size-2 shrink-0 rounded-full", DOT_OF[runTone(r)])} />
                <span className="font-medium text-foreground">Run #{shortRunId(r.id)}</span>
                <span className="min-w-0 flex-1 truncate text-muted-foreground">
                  {t.label}
                  {r.outcome === "NO_CHANGE" ? " · nothing changed" : ""}
                </span>
                {r.duration_ms > 0 && <span className="tabular-nums text-muted-foreground">{formatStepDuration(r.duration_ms)}</span>}
                <span className="w-[88px] text-right tabular-nums text-muted-foreground-soft">{shortWhen(r.started_at)}</span>
              </button>
            )
          })}
        </div>
      )}
      <div className="flex flex-wrap items-center gap-2">
        {primary}
        <Button size="sm" variant="outline" onClick={() => onOpenRoutine(routine.slug)}>
          Open routine
        </Button>
        <Button size="sm" variant="ghost" onClick={() => onOpenRoutine(routine.slug, "steps")}>
          <PenLine className="size-3.5" aria-hidden />
          Edit steps
        </Button>
        {folders?.onMove && <MoveToFolderMenu folders={folders} slugs={[routine.slug]} current={routine.folder_id} />}
      </div>
    </div>
  )
}

const DOT_OF: Record<QuietTone, string> = {
  neutral: "bg-muted-foreground-soft",
  attention: "bg-warn",
  running: "bg-primary",
  bad: "bg-destructive",
  good: "bg-success",
}

/* ------------------------------------------------------------ runs */

/** The fields a run row reads; a list run and a routine's run record both have them. */
export interface QuietRun {
  id: string
  pipeline_slug: string
  pipeline_name?: string
  status: string
  outcome?: string
  started_at: string
  duration_ms: number
  triggered_via?: string
  error_message?: string
  cost_usd?: number
}

/** Runs as quiet rows (All runs, a routine's runs): detail under the row with Open run. */
export function RoutineRunsQuietList({
  runs,
  loading,
  error,
  onRetry,
  showRoutine = true,
  label = "Runs",
  onOpenRun,
  limit,
}: {
  runs: QuietRun[]
  loading?: boolean
  /** The last read failed; with no rows to keep, that is said instead of "No runs yet". */
  error?: string | null
  onRetry?: () => void
  showRoutine?: boolean
  label?: string
  onOpenRun: (slug: string, runId: string) => void
  limit?: number
}) {
  const { toggle, isOpen } = useQuietOpen()
  const [shown, setShown] = React.useState(limit ?? Infinity)
  if (loading && runs.length === 0) return <PageLoading />
  if (error && runs.length === 0) return <PageError title="Runs could not load" description="Try again in a moment." onRetry={onRetry} />
  if (runs.length === 0) return <PageEmpty icon={List} title="No runs yet" description="Every run shows here, newest first." />
  const list = runs.slice(0, shown)
  return (
    <div className="flex flex-col gap-2">
      <QuietList label={label}>
        {list.map((r) => {
          const t = runBarTone(r)
          const name = r.pipeline_name || r.pipeline_slug
          return (
            <QuietRow
              key={r.id}
              id={`run-${r.id}`}
              tone={runTone(r)}
              title={showRoutine ? name : `Run #${shortRunId(r.id)}`}
              reason={`${t.label}${r.outcome === "NO_CHANGE" ? " · nothing changed" : ""}${showRoutine ? ` · #${shortRunId(r.id)}` : ""}`}
              who={(r.triggered_via && TRIGGER_WORD[r.triggered_via]) || r.triggered_via || "By hand"}
              time={<span className="inline-block w-[88px] text-right">{shortWhen(r.started_at)}</span>}
              open={isOpen(r.id)}
              onToggle={() => toggle(r.id)}
            >
              <div className="flex flex-col gap-2 pt-1" data-testid="run-row-detail">
                {r.error_message && <p className="max-w-prose text-label text-muted-foreground">{r.error_message}</p>}
                <dl className="grid max-w-[640px] grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-1 text-label">
                  <dt className="text-muted-foreground">Result</dt>
                  <dd>{t.label}</dd>
                  <dt className="text-muted-foreground">Started</dt>
                  <dd>
                    {r.started_at ? new Date(r.started_at).toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "short" }) : "Not started"} ·{" "}
                    {((r.triggered_via && TRIGGER_WORD[r.triggered_via]) || r.triggered_via || "by hand").toLowerCase()}
                  </dd>
                  {r.duration_ms > 0 && (
                    <>
                      <dt className="text-muted-foreground">Took</dt>
                      <dd>{formatStepDuration(r.duration_ms)}</dd>
                    </>
                  )}
                  {isCostShown(r.cost_usd) && (
                    <>
                      <dt className="text-muted-foreground">Cost</dt>
                      <dd>${r.cost_usd!.toFixed(2)}</dd>
                    </>
                  )}
                </dl>
                <div className="flex flex-wrap gap-2">
                  <Button size="sm" onClick={() => onOpenRun(r.pipeline_slug, r.id)}>
                    Open run
                  </Button>
                </div>
              </div>
            </QuietRow>
          )
        })}
      </QuietList>
      {runs.length > shown && (
        <button type="button" className="w-fit text-label text-muted-foreground hover:text-foreground" onClick={() => setShown((n) => n + 12)}>
          Show {Math.min(12, runs.length - shown)} more
        </button>
      )}
    </div>
  )
}

/* ------------------------------------------------------------ drafts */

export function RoutineDraftsQuietList({
  drafts,
  routines,
  onOpenRoutine,
}: {
  drafts: RoutineDraftListEntry[] | null
  routines: Pipeline[]
  onOpenRoutine: (slug: string) => void
}) {
  const { toggle, isOpen } = useQuietOpen()
  if (drafts == null) return <PageLoading />
  if (drafts.length === 0)
    return <PageEmpty icon={PenLine} title="No drafts" description="A draft holds changes that are not live yet, or a new routine before it is published." />
  const bySlug = new Map(routines.map((r) => [r.slug, r]))
  return (
    <div className="flex flex-col gap-3">
      <p className="text-label text-muted-foreground" data-testid="routines-summary">
        {drafts.length} {drafts.length === 1 ? "draft" : "drafts"} · not live · each one is tested and published by a person
      </p>
      <QuietList label="Drafts">
        {drafts.map((d) => {
          const routine = bySlug.get(d.slug)
          const isNew = !routine || !(routine.head_version ?? 0)
          return (
            <QuietRow
              key={d.slug}
              id={`draft-${d.slug}`}
              tone={isNew ? "attention" : "neutral"}
              title={routine?.name || d.slug}
              reason={isNew ? "not live yet" : "changes not live"}
              who={`draft r${d.revision}`}
              time={d.updated_at ? shortWhen(d.updated_at) : undefined}
              open={isOpen(d.slug)}
              onToggle={() => toggle(d.slug)}
            >
              <div className="flex flex-col gap-2 pt-1">
                {routine?.description && <p className="max-w-prose text-body text-foreground/85">{routine.description}</p>}
                <p className="text-label text-muted-foreground">
                  {isNew ? "A new routine. Nothing runs until it is published." : `The live version keeps running until these changes are published.`}
                </p>
                <div className="flex flex-wrap gap-2">
                  <Button size="sm" onClick={() => onOpenRoutine(d.slug)}>
                    Open draft
                  </Button>
                </div>
              </div>
            </QuietRow>
          )
        })}
      </QuietList>
    </div>
  )
}
