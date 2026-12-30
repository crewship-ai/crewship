"use client"

import { useEffect, useState } from "react"
import {
  AlertCircle,
  Check,
  ChevronDown,
  ChevronRight,
  Clock,
  Loader2,
  PauseCircle,
} from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import { cn } from "@/lib/utils"
import { Skeleton } from "@/components/ui/skeleton"
import { apiFetch } from "@/lib/api-fetch"

// WaitpointRunDetail fetches the underlying pipeline run + its
// definition and renders a step-by-step progress view: green checks
// for completed steps, the paused-here marker on the current step,
// dim circles for steps that haven't run yet, plus expandable JSON
// outputs for any step that has produced one.
//
// Two fetches because the data lives in two surfaces — pipeline_runs
// has the runtime state (current_step_id, step_outputs) while the
// pipeline definition has the step list. We don't denormalize the
// definition into pipeline_runs because the DSL evolves; the run
// row stores pipeline_version so on rollback we can still resolve
// the historical structure (deferred to v2).

interface RunResponse {
  id: string
  workspace_id: string
  pipeline_id: string
  pipeline_slug: string
  status: string
  current_step_id: string
  step_outputs: Record<string, unknown> | null
  output: string
  started_at: string
  ended_at: string
  error_message: string
  failed_at_step: string
  triggered_via: string
  triggered_by_id: string
  inputs: Record<string, unknown> | null
}

interface DSLStep {
  id: string
  type: string
  agent_slug?: string
  prompt?: string
  wait?: { kind: string; approval_prompt?: string }
}

interface PipelineDetail {
  id: string
  slug: string
  name: string
  definition?: { name?: string; steps?: DSLStep[] }
}

export function WaitpointRunDetail({
  workspaceId,
  pipelineRunId,
  inboxResolved = false,
}: {
  workspaceId: string
  pipelineRunId: string
  // Set when the parent inbox item is already resolved so we can
  // tone down the "live" chip — the user already actioned this and
  // the executor either advanced or it's a fake demo seed; either
  // way "live" pulsing is misleading once the decision is recorded.
  inboxResolved?: boolean
}) {
  const [run, setRun] = useState<RunResponse | null>(null)
  const [pipeline, setPipeline] = useState<PipelineDetail | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [unavailable, setUnavailable] = useState(false)

  // Pipeline definition is fetched once per slug — it doesn't change
  // mid-flight. Run state, by contrast, is polled every 3s while the
  // run is in a non-terminal state so the user sees step transitions
  // happen in real time after they Approve. Without the poll the
  // panel froze at "paused at step 3" even though the runtime had
  // already moved on, which is exactly the stale-state complaint
  // we're fixing.
  useEffect(() => {
    let cancelled = false
    let timer: ReturnType<typeof setTimeout> | null = null
    let withheld: string | null = null

    const fetchRun = async (): Promise<RunResponse | null> => {
      const res = await apiFetch(
        `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipeline-runs/${encodeURIComponent(pipelineRunId)}`,
      )
      // Gone, or not told apart from it. A run this person may not read says why.
      if (!cancelled) setUnavailable(res.status === 404)
      if (res.status === 403) {
        const body = (await res.json().catch(() => null)) as { error?: string } | null
        if (body?.error) withheld = body.error
      }
      if (!res.ok) return null
      return (await res.json()) as RunResponse
    }

    const fetchPipeline = async (slug: string) => {
      const res = await apiFetch(
        `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/${encodeURIComponent(slug)}`,
      )
      if (res.ok) return (await res.json()) as PipelineDetail
      return null
    }

    async function tick(initial: boolean) {
      if (cancelled) return
      try {
        const runData = await fetchRun()
        if (cancelled) return
        if (!runData) {
          if (initial) {
            setError(withheld ?? `run lookup failed`)
            setLoading(false)
            return
          }
          // Transient lookup failure on a follow-up poll (network
          // blip, server restart). Don't tear down the panel; just
          // re-arm so the next tick can recover. Without this a
          // single bad fetch would freeze the live view forever.
          timer = setTimeout(() => tick(false), 3000)
          return
        }
        setRun(runData)

        if (initial) {
          if (runData.pipeline_slug) {
            const pipeData = await fetchPipeline(runData.pipeline_slug)
            if (!cancelled && pipeData) setPipeline(pipeData)
          }
          setLoading(false)
        }

        // Re-arm only while the run is still doing something. Terminal
        // states ("completed" / "failed" / "cancelled") freeze the
        // panel — the audit story is intact + we don't burn requests.
        if (
          runData.status === "running" ||
          runData.status === "queued" ||
          runData.status === "paused"
        ) {
          timer = setTimeout(() => tick(false), 3000)
        }
      } catch (e) {
        if (cancelled) return
        if (initial) {
          setError(e instanceof Error ? e.message : String(e))
          setLoading(false)
          return
        }
        // Same transient-recovery story as the !runData path: a
        // network throw on a follow-up tick should retry, not stop
        // polling.
        timer = setTimeout(() => tick(false), 3000)
      }
    }

    setLoading(true)
    setError(null)
    tick(true)

    return () => {
      cancelled = true
      if (timer) clearTimeout(timer)
    }
  }, [workspaceId, pipelineRunId])

  if (loading) {
    return (
      <div className="space-y-2 rounded-md border border-foreground/[0.06] bg-card/30 p-3">
        <Skeleton className="h-4 w-32" />
        <Skeleton className="h-12 w-full" />
        <Skeleton className="h-12 w-full" />
      </div>
    )
  }
  if (error && unavailable) {
    return (
      <p className="rounded-md border border-foreground/[0.06] bg-card/30 p-3 text-xs text-muted-foreground">
        The details of this run are not available to you. It may belong to a private chat, or it has been removed. You can still decide.
      </p>
    )
  }
  if (error) {
    return (
      <div className="rounded-md border border-destructive/30 bg-destructive/10 p-3 text-xs text-destructive">
        Could not load run: {error}
      </div>
    )
  }
  if (!run) {
    return (
      <div className="rounded-md border border-foreground/[0.06] bg-card/30 p-3 text-xs text-muted-foreground">
        Run not found — it may have been pruned.
      </div>
    )
  }

  const steps = pipeline?.definition?.steps ?? []
  const currentStepID = run.current_step_id
  const currentIdx = steps.findIndex((s) => s.id === currentStepID)
  const completedSteps = Object.keys(run.step_outputs ?? {})

  // Step status:
  //   - in step_outputs → completed
  //   - id === current_step_id → paused (the wait fired here)
  //   - not yet run → pending
  function stepStatus(step: DSLStep, idx: number): "done" | "paused" | "pending" {
    if (completedSteps.includes(step.id)) return "done"
    if (step.id === currentStepID || (currentIdx === -1 && idx === completedSteps.length)) {
      return "paused"
    }
    return "pending"
  }

  // Status icon + colour reflect what the polling has caught: amber
  // pause when still at the wait step, blue pulse while a downstream
  // step runs, green check on completion, red cross on failure.
  // Once the inbox item is resolved the "live" chip is misleading —
  // the user already actioned the decision; whatever progress the
  // executor makes belongs to /activity, not this audit panel.
  const isLive =
    !inboxResolved &&
    (run.status === "running" || run.status === "queued" || run.status === "paused")
  const isCompleted = run.status === "completed"
  const isFailed = run.status === "failed" || run.status === "cancelled"

  return (
    <div className="space-y-3">
      {/* Run summary header — colour shifts as the run progresses so
        * the user sees the post-approve transition without re-reading
        * the step list. Active = amber/blue pulse, completed = green,
        * failed = rose. */}
      <div
        className={cn(
          "flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2",
          isCompleted && "border-success/30 bg-success/5",
          isFailed && "border-destructive/30 bg-destructive/5",
          isLive && !isCompleted && !isFailed && "border-foreground/[0.06] bg-card/30",
        )}
      >
        <div className="flex items-center gap-2">
          {isCompleted ? (
            <Check className="h-4 w-4 text-success" />
          ) : isFailed ? (
            <AlertCircle className="h-4 w-4 text-destructive" />
          ) : run.current_step_id && completedSteps.includes(run.current_step_id) ? (
            <Spinner className="h-4 w-4 text-primary" />
          ) : (
            <PauseCircle className="h-4 w-4 text-warn" />
          )}
          <div>
            <div className="text-xs font-medium">{pipeline?.name || run.pipeline_slug}</div>
            <div className="font-mono text-[10px] text-muted-foreground">
              {run.id} · {run.status}
              {isLive && <span className="ml-1 text-primary/70">· live</span>}
            </div>
          </div>
        </div>
        <a
          href={`/activity?run=${encodeURIComponent(run.id)}`}
          className="rounded bg-primary/10 px-2 py-1 text-[11px] font-medium text-primary hover:bg-primary/20"
        >
          Open in Activity →
        </a>
      </div>

      {/* Step progression */}
      {steps.length > 0 ? (
        <div className="rounded-md border border-foreground/[0.06] bg-card/30">
          <div className="border-b border-foreground/[0.06] px-3 py-2 text-[10px] font-medium uppercase tracking-wider text-muted-foreground/60">
            {/* Status label + step index reflect the actual run, not
              * a hardcoded "paused at step N+1". A completed run
              * shouldn't read as still paused, and the index is
              * clamped to [1, steps.length] so an off-by-one in
              * current_step_id can't render "step 5 of 4". */}
            {(() => {
              const statusLabel = isCompleted
                ? "completed"
                : isFailed
                  ? "failed"
                  : run.status === "running" && completedSteps.length > 0
                    ? "running"
                    : "paused"
              const rawIdx = Math.max(currentIdx, completedSteps.length) + 1
              const clampedIdx = Math.min(Math.max(rawIdx, 1), steps.length)
              return `Progress · ${statusLabel} at step ${clampedIdx} of ${steps.length}`
            })()}
          </div>
          <ol className="divide-y divide-foreground/[0.04]">
            {steps.map((step, idx) => {
              const status = stepStatus(step, idx)
              const stepOutput = run.step_outputs?.[step.id]
              return (
                <StepRow
                  key={step.id}
                  step={step}
                  index={idx + 1}
                  status={status}
                  output={stepOutput}
                />
              )
            })}
          </ol>
        </div>
      ) : (
        <div className="rounded-md border border-foreground/[0.06] bg-card/30 p-3 text-xs text-muted-foreground">
          Pipeline definition unavailable; showing accumulated outputs only.
        </div>
      )}

      {/* Inputs panel */}
      {run.inputs && Object.keys(run.inputs).length > 0 && (
        <CollapsiblePanel title="Inputs">
          <pre className="overflow-auto p-2 font-mono text-[11px]">{JSON.stringify(run.inputs, null, 2)}</pre>
        </CollapsiblePanel>
      )}
    </div>
  )
}

function StepRow({
  step,
  index,
  status,
  output,
}: {
  step: DSLStep
  index: number
  status: "done" | "paused" | "pending"
  output: unknown
}) {
  const [expanded, setExpanded] = useState(status === "paused")
  const hasOutput = output != null
  const panelId = `wp-step-output-${step.id}`

  return (
    <li>
      <button
        type="button"
        onClick={() => {
          // aria-disabled (vs the native disabled attribute) keeps the
          // button in the tab order so keyboard-only users can still
          // focus a step row that has no expandable output. Without
          // this, tab skips entirely past pending / no-output steps.
          if (!hasOutput) return
          setExpanded((v) => !v)
        }}
        aria-disabled={!hasOutput}
        aria-expanded={hasOutput ? expanded : undefined}
        aria-controls={hasOutput && expanded ? panelId : undefined}
        className={cn(
          "flex w-full items-center gap-2 px-3 py-2 text-left transition-colors",
          hasOutput ? "hover:bg-foreground/[0.02]" : "cursor-default opacity-70",
          status === "paused" && "bg-warn/5",
        )}
      >
        <StepMarker status={status} />
        <span className="font-mono text-[10px] text-muted-foreground/60">{index}.</span>
        {/* Name and kind on one line that never squeezes them (owner,
            19. 10.: "approve" wrapped letter by letter, the chip stood on
            end); what the step does is a line of its own below. */}
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <span className="shrink-0 whitespace-nowrap text-xs font-medium">{step.id}</span>
            <span className="shrink-0 whitespace-nowrap rounded bg-foreground/[0.06] px-1.5 py-0.5 text-[9px] font-mono text-muted-foreground">
              {step.type}
            </span>
          </div>
          {step.type === "wait" && step.wait?.approval_prompt && (
            <span data-slot="step-description" className="mt-0.5 block truncate text-[10px] text-muted-foreground">
              {step.wait.approval_prompt}
            </span>
          )}
          {step.type === "agent_run" && step.agent_slug && (
            <span data-slot="step-description" className="mt-0.5 block truncate text-[10px] text-muted-foreground">
              {step.agent_slug}
            </span>
          )}
        </div>
        {output != null && (
          <span className="text-muted-foreground/40">
            {expanded ? <ChevronDown className="h-3 w-3" /> : <ChevronRight className="h-3 w-3" />}
          </span>
        )}
      </button>
      {expanded && hasOutput && (
        <div id={panelId} role="region" className="border-t border-foreground/[0.04] bg-card/20">
          <pre className="overflow-auto px-3 py-2 font-mono text-[11px] text-foreground/80">
            {typeof output === "string" ? output : JSON.stringify(output, null, 2)}
          </pre>
        </div>
      )}
    </li>
  )
}

// A step-progress glyph (check, clock, empty ring) with no word: a marker in
// a list of steps, not a status pill.
function StepMarker({ status }: { status: "done" | "paused" | "pending" }) {
  if (status === "done") {
    return (
      <span className="flex h-4 w-4 shrink-0 items-center justify-center rounded-full bg-success/20 text-success">
        <Check className="h-2.5 w-2.5" />
      </span>
    )
  }
  if (status === "paused") {
    return (
      <span className="flex h-4 w-4 shrink-0 items-center justify-center rounded-full bg-warn/30 text-warn">
        <Clock className="h-2.5 w-2.5 animate-pulse" />
      </span>
    )
  }
  return <span className="h-4 w-4 shrink-0 rounded-full border border-muted-foreground/30" />
}

function CollapsiblePanel({ title, children }: { title: string; children: React.ReactNode }) {
  const [open, setOpen] = useState(false)
  // Slug the title to derive a deterministic id for aria-controls so
  // the toggle button + panel stay linked across re-renders.
  const panelId = `wp-panel-${title.toLowerCase().replace(/[^a-z0-9]+/g, "-")}`
  return (
    <div className="overflow-hidden rounded-md border border-foreground/[0.06] bg-card/30">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
        // aria-controls is only valid when the controlled element is
        // in the DOM — we render the region conditionally below, so
        // omit the attribute when collapsed to satisfy ARIA spec.
        aria-controls={open ? panelId : undefined}
        className="flex w-full items-center gap-2 px-3 py-2 text-[10px] font-medium uppercase tracking-wider text-muted-foreground hover:bg-foreground/[0.02]"
      >
        {open ? <ChevronDown className="h-3 w-3" /> : <ChevronRight className="h-3 w-3" />}
        {title}
      </button>
      {open && <div id={panelId} role="region" className="border-t border-foreground/[0.06]">{children}</div>}
    </div>
  )
}

// Suppress unused warning when AlertCircle / Loader2 are referenced only in branches.
void AlertCircle
void Loader2
