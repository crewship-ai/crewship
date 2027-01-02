"use client"

// Activity as one quiet list (Harbor 4, v76 — owner's proposal 1 "Quiet list").
//
//   row      dot · what · where it came from / why · who · time, on one line
//   detail   opens UNDER the row (no right-side Peek): the summary, the
//            question when it waits for a person, how it connects, the facts,
//            related objects, and the main action (Open run, Open issue…)
//
// One row open at a time; the list owns which. The same row serves work
// (runs, agent work), changes (journal records) and stories (several updates
// to one object on one day).

import { writeClipboard } from "@/lib/clipboard"
import * as React from "react"
import Link from "next/link"
import { ChevronRight, CircleDot, ExternalLink, Hand, Link2, RotateCcw, Square, Workflow } from "lucide-react"

import { QuietRow, type QuietTone } from "@/components/layout/quiet-row"
import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { routineViewHref } from "@/components/features/routines/routine-navigation"
import {
  CHANGE_KIND_LABEL,
  WORK_SOURCE_LABEL,
  WORK_STATUS_LABEL,
  changeSentence,
  whenLabel,
  type ChangeItem,
  type FeedGroup,
  type FeedItem,
  type StoryItem,
  type WorkItem,
  type WorkStatus,
} from "@/lib/activity-feed"
import { workflowHandle, workflowSentence } from "@/lib/activity-lenses"
import { runActions } from "@/lib/activity-run"
import { formatDurationMs } from "@/lib/activity-stream"
import { apiFetch } from "@/lib/api-fetch"
import { toast } from "@/lib/toast"
import { cn } from "@/lib/utils"
import { fullLink } from "@/lib/public-address"

import { CHANGE_ICON, SOURCE_ICON, type AgentResolver } from "./activity-feed-table"

const TONE: Record<WorkStatus, QuietTone> = {
  running: "running",
  waiting: "attention",
  failed: "bad",
  completed: "good",
  stopped: "neutral",
}

export interface QuietDetailActions {
  workspaceId: string
  role: string | null
  now: number
  routineName: (slug: string) => string | undefined
  /** The work's own page: the routine run, or the agent work. */
  onOpenFull: (item: WorkItem) => void
  /** Activity narrowed to one routine or one issue. */
  onShowRoutine: (slug: string, oneByOne?: boolean) => void
  onShowIssue: (id: string) => void
  /** The change's full journal record. */
  onOpenRecord: (item: ChangeItem) => void
  /** Something changed on the server (stopped, started again). */
  onChanged: () => void
  /** A run by id: Run again opens the run it started. */
  onOpenRun?: (runId: string) => void
}

function took(w: WorkItem): string {
  if (w.durationMs == null) return w.active ? "running" : "—"
  return formatDurationMs(w.durationMs)
}

/** The short reason after the title: where it came from, then its state when that matters. */
export function workReason(w: WorkItem): { text: string; tone?: "warn" | "bad" } {
  const from = w.origin || WORK_SOURCE_LABEL[w.source]
  if (w.runs) return { text: `${from} · ${w.runs.length} runs · all completed` }
  if (w.status === "waiting") return { text: `${from} · waits for a person`, tone: "warn" }
  if (w.status === "failed") {
    const c = w.chain
    return { text: `${from} · ${c.runs > 1 && c.failed_runs > 0 ? `${c.failed_runs} of ${c.runs} runs could not finish` : "could not finish"}`, tone: "bad" }
  }
  if (w.status === "stopped") return { text: `${from} · stopped` }
  if (w.issues.length > 0) return { text: `${from} · ${w.issues.slice(0, 2).map((i) => i.label).join(", ")}` }
  return { text: from }
}

function Who({ id, name, resolve }: { id?: string; name: string; resolve?: AgentResolver }) {
  const r = id ? resolve?.(id) : undefined
  return (
    <span className="inline-flex min-w-0 items-center gap-1.5">
      {id && <AgentAvatar seed={r?.seed ?? id} style={r?.style} alt="" className="size-[18px] shrink-0 rounded-full" />}
      <span className="truncate">{r?.name ?? name}</span>
    </span>
  )
}

/* ------------------------------------------------------------------ *
 *  The list
 * ------------------------------------------------------------------ */

export function ActivityQuietList({
  groups,
  openId,
  onToggle,
  resolveAgent,
  actions,
  label = "Activity",
}: {
  groups: FeedGroup[]
  openId: string | null
  onToggle: (item: FeedItem) => void
  resolveAgent?: AgentResolver
  actions: QuietDetailActions
  label?: string
}) {
  const { now } = actions
  return (
    // One group per heading: each is its own list, named by its heading, so a screen reader hears
    // "Today, list, 4 items" instead of a heading text wedged between list items.
    <div role="group" aria-label={label} data-slot="activity-quiet-list" className="overflow-hidden rounded-lg border border-border bg-card">
      {groups.map((g) => (
        <div key={g.key} className="border-b border-border last:border-b-0">
          <div aria-hidden className="flex items-center gap-2 border-b border-border px-3 pb-1 pt-2.5 text-label font-medium text-muted-foreground">
            {g.label}
            <span className="font-mono text-micro text-muted-foreground-soft">{g.items.length}</span>
          </div>
          <div role="list" aria-label={`${g.label} · ${g.items.length}`}>
          {g.items.map((x) => {
            const open = openId === x.id
            return (
              <div key={x.id} role="listitem" data-row-id={x.id} className="border-b border-border last:border-b-0">
                {x.type === "work" ? (
                  <QuietRow
                    id={x.id}
                    tone={TONE[x.status]}
                    title={
                      <>
                        {x.title}
                        {x.runs && <span className="ml-1.5 font-mono text-micro font-normal text-muted-foreground">×{x.runs.length}</span>}
                      </>
                    }
                    reason={(() => {
                      const r = workReason(x)
                      return <span className={cn(r.tone === "warn" && "text-warn", r.tone === "bad" && "text-destructive")}>{r.text}</span>
                    })()}
                    who={x.agents[0] ? <Who id={x.agents[0].id} name={x.agents[0].name + (x.agents.length > 1 ? ` +${x.agents.length - 1}` : "")} resolve={resolveAgent} /> : undefined}
                    time={x.active ? took(x) : whenLabel(x.ts, now)}
                    open={open}
                    onToggle={() => onToggle(x)}
                  >
                    <WorkDetail item={x} {...actions} />
                  </QuietRow>
                ) : x.type === "story" ? (
                  <QuietRow
                    id={x.id}
                    title={
                      <>
                        {x.title}
                        <span className="ml-1.5 font-mono text-micro font-normal text-muted-foreground">{x.items.length} updates</span>
                      </>
                    }
                    reason={x.flow}
                    who={<Who id={x.agents[0]?.id} name={x.who[0] + (x.who.length > 1 ? ` +${x.who.length - 1}` : "")} resolve={resolveAgent} />}
                    time={whenLabel(x.ts, now)}
                    open={open}
                    onToggle={() => onToggle(x)}
                  >
                    <StoryDetail item={x} {...actions} />
                  </QuietRow>
                ) : (
                  <QuietRow
                    id={x.id}
                    title={x.object}
                    reason={`${CHANGE_KIND_LABEL[x.kind]} · ${x.action}`}
                    who={<Who id={x.agentId} name={x.who} resolve={resolveAgent} />}
                    time={whenLabel(x.ts, now)}
                    open={open}
                    onToggle={() => onToggle(x)}
                  >
                    <ChangeDetail item={x} {...actions} />
                  </QuietRow>
                )}
              </div>
            )
          })}
          </div>
        </div>
      ))}
    </div>
  )
}

/* ------------------------------------------------------------------ *
 *  Detail pieces
 * ------------------------------------------------------------------ */

const fmtFull = (ms: number) =>
  new Date(ms).toLocaleString("en-GB", { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hour12: false })

function Facts({ rows }: { rows: ([string, React.ReactNode] | null | false)[] }) {
  return (
    <dl className="grid grid-cols-[minmax(84px,auto)_minmax(0,1fr)] gap-x-4 gap-y-1 text-label">
      {rows.filter((r): r is [string, React.ReactNode] => !!r).map(([k, v]) => (
        <React.Fragment key={k}>
          <dt className="text-muted-foreground">{k}</dt>
          <dd className="min-w-0 text-foreground">{v}</dd>
        </React.Fragment>
      ))}
    </dl>
  )
}

function Chain({ steps }: { steps: { icon: React.ComponentType<{ className?: string }>; label: string }[] }) {
  return (
    <div className="flex flex-wrap items-center gap-x-1.5 gap-y-1 text-label text-muted-foreground" aria-label="How it connects">
      {steps.map((s, i) => {
        const Icon = s.icon
        return (
          <React.Fragment key={i}>
            {i > 0 && <ChevronRight className="size-3 text-muted-foreground-soft" aria-hidden />}
            <span className="inline-flex min-w-0 items-center gap-1">
              <Icon className="size-3.5 shrink-0" aria-hidden />
              <span className="truncate">{s.label}</span>
            </span>
          </React.Fragment>
        )
      })}
    </div>
  )
}

function Chip({ icon: Icon, label, href, onClick }: { icon: React.ComponentType<{ className?: string }>; label: string; href?: string; onClick?: () => void }) {
  const cls = "kit-tap inline-flex max-w-full items-center gap-1.5 rounded-md border border-border bg-card px-2 py-0.5 text-label text-foreground hover:border-line-strong"
  const body = (
    <>
      <Icon className="size-3.5 shrink-0 text-muted-foreground" />
      <span className="truncate">{label}</span>
    </>
  )
  if (href) return <Link href={href} className={cls}>{body}</Link>
  if (onClick) return <button type="button" onClick={onClick} className={cls}>{body}</button>
  return <span className={cls}>{body}</span>
}

function TextLink({ onClick, children }: { onClick: () => void; children: React.ReactNode }) {
  return (
    <button type="button" onClick={onClick} className="kit-tap inline-flex min-w-0 max-w-full items-center gap-0.5 text-label font-medium text-primary hover:underline">
      <span className="truncate">{children}</span>
      <ChevronRight className="size-3 shrink-0" aria-hidden />
    </button>
  )
}

function copyLink(param: string, id: string) {
  if (typeof window === "undefined") return
  const url = fullLink(`/activity?${param}=${encodeURIComponent(id)}`)
  void writeClipboard(url).then(
    () => toast.success("Link copied"),
    () => toast.error("Could not copy the link"),
  )
}

function Actions({ children, copy }: { children?: React.ReactNode; copy?: () => void }) {
  return (
    <div className="flex flex-wrap items-center gap-2 pt-1">
      {children}
      <span className="flex-1" />
      {copy && (
        <Button size="sm" variant="ghost" onClick={copy}>
          <Link2 className="size-3.5" aria-hidden />
          Copy link
        </Button>
      )}
    </div>
  )
}

/* ------------------------------------------------------------------ *
 *  Work
 * ------------------------------------------------------------------ */

export function WorkDetail({
  item,
  workspaceId,
  role,
  now,
  routineName,
  onOpenFull,
  onShowRoutine,
  onShowIssue,
  onChanged,
  onOpenRun,
}: QuietDetailActions & { item: WorkItem }) {
  const c = item.chain
  const rname = item.routineSlug ? (routineName(item.routineSlug) ?? item.routineSlug) : undefined
  const isRoutineRun = c.kind !== "assignment" && !!item.routineSlug
  const [confirm, setConfirm] = React.useState<"stop" | "again" | null>(null)
  const can = runActions(item.active ? "running" : "completed", role)
  const canStop = isRoutineRun && !item.runs && item.active && can.stop
  const canAgain = isRoutineRun && !item.runs && !item.active && can.retry
  const firstIssue = (c.issues ?? []).find((i) => i.identifier)
  const SourceIcon = SOURCE_ICON[item.source]

  async function stop() {
    const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/runs/${encodeURIComponent(item.id)}/cancel`, { method: "POST" })
    if (!res.ok) {
      toast.error(`Could not stop it: HTTP ${res.status}`)
      return
    }
    toast.success("Stopping — the run halts before its next step")
    onChanged()
  }
  async function again() {
    const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/runs/${encodeURIComponent(item.id)}/replay`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    })
    const body = (await res.json().catch(() => ({}))) as { run_id?: string; error?: string }
    if (!res.ok) {
      toast.error(`Could not start it again: ${body.error || `HTTP ${res.status}`}`)
      return
    }
    toast.success("Started again with the same input")
    onChanged()
    if (body.run_id) onOpenRun?.(body.run_id)
  }

  const steps = [
    { icon: SourceIcon, label: c.started_by?.trim() || WORK_SOURCE_LABEL[item.source] },
    { icon: isRoutineRun ? Workflow : CircleDot, label: item.runs ? `${rname} · ${item.runs.length} runs` : isRoutineRun ? `${item.title} · ${workflowHandle(item.id)}` : item.title },
    ...(c.issues ?? []).slice(0, 3).map((i) => ({ icon: CircleDot, label: [i.identifier, i.title].filter(Boolean).join(" ") || i.id })),
  ]

  return (
    <div className="grid gap-2.5 pt-1" data-testid="activity-row-detail">
      <p className="text-body text-foreground/80">{workflowSentence(c, rname)}</p>
      {item.status === "waiting" && (
        <div className="flex items-start gap-2 rounded-md border border-border bg-muted/50 px-3 py-2 text-body">
          <Hand className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
          <span>
            <b className="block font-semibold">{item.agents[0]?.name ?? "The run"} waits for a person</b>
            Open the run to answer or decide; the work continues after that.
          </span>
        </div>
      )}
      {/* The sentence above already says cause → work; the chain earns its
          line only when the work reached issues (rule 1). */}
      {steps.length > 2 && <Chain steps={steps} />}
      <Facts
        rows={[
          ["Status", WORK_STATUS_LABEL[item.status]],
          item.agents.length > 0 && ["Done by", item.agents.map((a) => a.name).join(", ")],
          ["Started", `${fmtFull(item.ts)} · ${WORK_SOURCE_LABEL[item.source]}`],
          ["Took", item.durationMs == null ? (item.active ? "still running" : "—") : `${formatDurationMs(item.durationMs)}${item.runs ? " on average" : ""}`],
          c.runs > 1 && !item.runs && ["Runs", `${c.runs}${c.failed_runs > 0 ? ` · ${c.failed_runs} could not finish` : ""}`],
        ]}
      />
      {item.runs && (
        <div className="grid gap-0.5" aria-label={`Runs in this group · ${item.runs.length}`}>
          {item.runs.slice(0, 8).map((r) => (
            <button
              key={r.id}
              type="button"
              onClick={() => onOpenFull(r)}
              className="kit-tap flex items-center gap-2 rounded-md px-1.5 py-1 text-left text-label hover:bg-muted"
            >
              <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", r.status === "failed" ? "bg-destructive" : "bg-success")} />
              <span className="font-mono">{workflowHandle(r.id)}</span>
              <span className="text-muted-foreground">
                {whenLabel(r.ts, now)} · {r.durationMs == null ? "—" : formatDurationMs(r.durationMs)}
              </span>
            </button>
          ))}
        </div>
      )}
      {(item.routineSlug || (c.issues ?? []).length > 0) && (
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          {item.routineSlug && <Chip icon={Workflow} label={rname!} href={routineViewHref(item.routineSlug, "definition")} />}
          {(c.issues ?? []).slice(0, 4).map((i) =>
            i.identifier ? (
              <Chip key={i.id} icon={CircleDot} label={i.identifier} href={`/issues/${encodeURIComponent(i.identifier)}`} />
            ) : (
              <Chip key={i.id} icon={CircleDot} label={i.title || i.id} onClick={() => onShowIssue(i.id)} />
            ),
          )}
          {item.routineSlug ? (
            <TextLink onClick={() => onShowRoutine(item.routineSlug!, !!item.runs)}>{item.runs ? `All runs of ${rname}, one by one` : `Everything about ${rname}`}</TextLink>
          ) : (
            c.issues?.[0] && <TextLink onClick={() => onShowIssue(c.issues![0].id)}>Everything about {c.issues[0].identifier || c.issues[0].title || "this issue"}</TextLink>
          )}
        </div>
      )}
      {/* A bundle of repeated runs has no address of its own: no Copy link on it. */}
      <Actions copy={item.runs ? undefined : () => copyLink("run", item.id)}>
        {item.runs ? (
          <Button size="sm" onClick={() => onShowRoutine(item.routineSlug!, true)}>
            All runs, one by one
          </Button>
        ) : (
          <Button size="sm" onClick={() => onOpenFull(item)}>
            <ExternalLink className="size-3.5" aria-hidden />
            {isRoutineRun ? "Open run" : "Open work"}
          </Button>
        )}
        {firstIssue && (
          <Button size="sm" variant="outline" asChild>
            <Link href={`/issues/${encodeURIComponent(firstIssue.identifier!)}`}>Open issue</Link>
          </Button>
        )}
        {canStop && (
          <Button size="sm" variant="ghost" onClick={() => setConfirm("stop")}>
            <Square className="size-3.5" aria-hidden />
            Stop
          </Button>
        )}
        {canAgain && (
          <Button size="sm" variant="ghost" onClick={() => setConfirm("again")}>
            <RotateCcw className="size-3.5" aria-hidden />
            Run again
          </Button>
        )}
      </Actions>
      <ConfirmDialog
        open={confirm === "stop"}
        onOpenChange={(o) => !o && setConfirm(null)}
        title={`Stop ${item.title}?`}
        description="The run halts before its next step."
        consequences={[
          { tone: "kept", text: "Steps that already finished keep their results." },
          { tone: "lost", text: "Steps that have not started will not run." },
        ]}
        confirmLabel="Stop run"
        destructive
        onConfirm={stop}
      />
      <ConfirmDialog
        open={confirm === "again"}
        onOpenChange={(o) => !o && setConfirm(null)}
        title={`Run ${item.title} again?`}
        description="A new run starts with the same input as this one."
        consequences={[{ tone: "kept", text: "This run and its results stay as they are." }]}
        confirmLabel="Run again"
        onConfirm={again}
      />
    </div>
  )
}

/* ------------------------------------------------------------------ *
 *  Change
 * ------------------------------------------------------------------ */

export function ChangeDetail({ item, routineName, onShowRoutine, onShowIssue, onOpenRecord }: QuietDetailActions & { item: ChangeItem }) {
  const [from, to] = item.diff ? item.diff.split(" → ") : []
  const rname = item.routineSlug ? (routineName(item.routineSlug) ?? item.routineSlug) : undefined
  const KindIcon = CHANGE_ICON[item.kind]
  return (
    <div className="grid gap-2.5 pt-1" data-testid="activity-row-detail">
      <p className="text-body text-foreground/80">{changeSentence(item)}</p>
      {from && to && (
        <div className="flex flex-wrap items-center gap-2 font-mono text-label">
          <span className="text-muted-foreground">What changed</span>
          <s className="text-muted-foreground">{from}</s>
          <span aria-hidden>→</span>
          <b className="font-semibold text-foreground">{to}</b>
        </div>
      )}
      <Facts
        rows={[
          ["By", item.who],
          ["When", fmtFull(item.ts)],
          ["Object", `${CHANGE_KIND_LABEL[item.kind]} · ${item.object}`],
        ]}
      />
      {(item.missionId || item.routineSlug) && (
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          {item.routineSlug && <Chip icon={Workflow} label={rname!} href={routineViewHref(item.routineSlug, "definition")} />}
          {item.missionId && <Chip icon={KindIcon} label={item.object} onClick={() => onShowIssue(item.missionId!)} />}
          {item.routineSlug ? (
            <TextLink onClick={() => onShowRoutine(item.routineSlug!)}>Everything about {rname}</TextLink>
          ) : (
            <TextLink onClick={() => onShowIssue(item.missionId!)}>Everything about {item.object}</TextLink>
          )}
        </div>
      )}
      <Actions copy={() => copyLink("entry", item.id)}>
        {item.routineSlug && (
          <Button size="sm" asChild>
            <Link href={routineViewHref(item.routineSlug, "definition")}>Open routine</Link>
          </Button>
        )}
        <Button size="sm" variant={item.routineSlug ? "outline" : "default"} onClick={() => onOpenRecord(item)}>
          Open full record
        </Button>
      </Actions>
    </div>
  )
}

/* ------------------------------------------------------------------ *
 *  Story
 * ------------------------------------------------------------------ */

export function StoryDetail({ item, now, onShowIssue, onOpenFull, onOpenRecord }: QuietDetailActions & { item: StoryItem }) {
  const word = item.objectKind === "issue" ? "issue" : "page"
  return (
    <div className="grid gap-2.5 pt-1" data-testid="activity-row-detail">
      <p className="text-body text-foreground/80">
        {item.items.length} updates about one {word} between {whenLabel(item.first, now)} and {whenLabel(item.ts, now)}. They are one row so the list stays readable.
      </p>
      <div className="grid gap-0.5">
        {item.items
          .slice()
          .reverse()
          .map((x) => (
            <button
              key={x.id}
              type="button"
              onClick={() => (x.type === "work" ? onOpenFull(x) : onOpenRecord(x))}
              className="kit-tap flex min-w-0 items-center gap-2 rounded-md px-1.5 py-1 text-left text-label hover:bg-muted"
            >
              <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", x.type === "work" ? (x.status === "failed" ? "bg-destructive" : "bg-success") : "bg-muted-foreground-soft")} />
              <b className="min-w-0 truncate font-medium">{x.type === "work" ? x.title : x.action}</b>
              <span className="min-w-0 truncate text-muted-foreground">
                {x.type === "work" ? WORK_STATUS_LABEL[x.status] : [x.diff, x.who].filter(Boolean).join(" · ")} · {whenLabel(x.ts, now)}
              </span>
            </button>
          ))}
      </div>
      <Actions>
        {item.missionId && (
          <Button size="sm" onClick={() => onShowIssue(item.missionId!)}>
            Everything about this {word}
          </Button>
        )}
      </Actions>
    </div>
  )
}
