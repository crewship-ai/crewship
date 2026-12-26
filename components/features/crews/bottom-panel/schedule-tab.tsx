"use client"

import { useEffect, useState } from "react"
import { Play } from "lucide-react"
import { cn } from "@/lib/utils"
import { useSessionSafe } from "@/hooks/use-auth"
import { beginRoutineAttempt } from "@/lib/routine-attempts"
import { apiFetch } from "@/lib/api-fetch"

import type { BottomPanelContext } from "./types"
import { PanelEmptyText, formatRelative, statusColor } from "./shared"
import { describeCron } from "@/lib/cron-describe"

// Subset of internal/api scheduleResponse we render.
interface Schedule {
  id: string
  name: string
  target_pipeline_slug?: string
  cron_expr: string
  timezone: string
  enabled: boolean
  last_run_at?: string
  last_status?: string
  last_run_id?: string
  next_run_at?: string
}

/**
 * Schedule — the recurring trigger for the selected routine: cron, timezone,
 * enabled state, next + last run. Includes a "Run now" action wired to
 * POST /api/v1/workspaces/{ws}/pipeline-schedules/{id}/run.
 * Reads the existing GET .../pipeline-schedules list and matches the row.
 */
export function ScheduleTab({ workspaceId, context }: { workspaceId: string; context: BottomPanelContext }) {
  const userId = useSessionSafe().data?.user.id
  const scope = context?.kind === "routine" ? [context.slug, context.scheduleId] : [context?.kind]
  // A late POST can finish its own receipt without updating a different selection.
  return <ScheduleSelection key={JSON.stringify([userId, workspaceId, ...scope])} workspaceId={workspaceId} context={context} userId={userId} />
}

function ScheduleSelection({ workspaceId, context, userId }: { workspaceId: string; context: BottomPanelContext; userId?: string }) {
  const [schedule, setSchedule] = useState<Schedule | null>(null)
  const [error, setError] = useState<string | null>(null)
  // A failed "Run now" must not wipe the loaded schedule — keep it separate
  // from the load error and surface it inline.
  const [actionError, setActionError] = useState<string | null>(null)
  const [loading, setLoading] = useState(true)
  const [running, setRunning] = useState(false)
  const [ran, setRan] = useState<"new" | "replayed" | null>(null)

  const isRoutine = context?.kind === "routine"
  const slug = isRoutine ? context.slug : null
  const scheduleId = isRoutine ? context.scheduleId : null

  useEffect(() => {
    if (!isRoutine) return
    let cancelled = false
    setLoading(true)
    setSchedule(null)
    setError(null)
    setActionError(null)
    // Clear the "Triggered ✓" state so a freshly selected routine doesn't
    // inherit the previous one's success button.
    setRan(null)
    apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-schedules`)
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`HTTP ${r.status}`))))
      .then((data: Schedule[]) => {
        if (cancelled) return
        const list = Array.isArray(data) ? data : []
        const match = list.find((s) =>
          (scheduleId && s.id === scheduleId) || (slug && s.target_pipeline_slug === slug),
        )
        setSchedule(match ?? null)
      })
      .catch((err) => { if (!cancelled) setError(err instanceof Error ? err.message : String(err)) })
      .finally(() => { if (!cancelled) setLoading(false) })
    return () => { cancelled = true }
  }, [isRoutine, slug, scheduleId, workspaceId])

  const runNow = async () => {
    if (!schedule || running) return
    setRunning(true)
    setRan(null)
    setActionError(null)
    try {
      const url = `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipeline-schedules/${encodeURIComponent(schedule.id)}/run`
      const attempt = await beginRoutineAttempt(userId, url, "schedule-now", "")
      const unknown = new Error("The routine may already be running. Retry to check the same start.")
      const r = await apiFetch(url, { method: "POST", headers: { "Idempotency-Key": attempt.key } }).catch(() => { throw unknown })
      const data = await r.json().catch(() => null)
      if (!r.ok) {
        if (r.status >= 500 || r.status === 408) throw unknown
        throw new Error(data?.error || data?.detail || `HTTP ${r.status}`)
      }
      if (typeof data?.run_id !== "string" || !data.run_id) throw unknown
      attempt.finish()
      setRan(r.headers?.get("Idempotency-Replayed") === "true" || data.status === "DEDUPED" || data.deduped === true ? "replayed" : "new")
    } catch (err) {
      setActionError(err instanceof Error ? err.message : String(err))
    } finally {
      setRunning(false)
    }
  }

  if (!context) return <PanelEmptyText>Select a routine to see its schedule.</PanelEmptyText>
  if (context.kind !== "routine") return <PanelEmptyText>Schedule is shown per routine.</PanelEmptyText>
  if (error) return <PanelEmptyText><span className="text-destructive">Failed to load: {error}</span></PanelEmptyText>
  if (loading) return <PanelEmptyText>Loading…</PanelEmptyText>
  if (!schedule) return <PanelEmptyText>This routine has no schedule — it runs only when triggered manually.</PanelEmptyText>

  const cells: Array<{ k: string; v: React.ReactNode }> = [
    { k: "Runs", v: (
      <span>
        {describeCron(schedule.cron_expr)}
        <span className="ml-2 font-mono text-[10px] text-muted-foreground-soft">{schedule.cron_expr}</span>
      </span>
    ) },
    { k: "Timezone", v: schedule.timezone || "UTC" },
    { k: "Status", v: <span className={schedule.enabled ? "text-success" : "text-muted-foreground"}>{schedule.enabled ? "Enabled" : "Paused"}</span> },
    { k: "Next run", v: schedule.next_run_at ? formatRelative(schedule.next_run_at) : "—" },
    { k: "Last run", v: schedule.last_run_at ? formatRelative(schedule.last_run_at) : "—" },
    { k: "Last status", v: schedule.last_status ? <span className={statusColor(schedule.last_status)}>{schedule.last_status}</span> : "—" },
  ]

  return (
    <div className="h-full overflow-y-auto p-4 text-xs">
      <div className="flex items-center justify-between mb-4">
        <div className="text-foreground font-medium">{schedule.name}</div>
        <button
          type="button"
          onClick={runNow}
          disabled={running}
          className={cn(
            "px-3 py-1.5 rounded-md text-xs flex items-center gap-1.5 transition-colors",
            ran ? "bg-success text-white" : "bg-primary text-white hover:bg-primary",
            running && "opacity-60",
          )}
        >
          <Play className="h-3 w-3" /> {running ? "Starting…" : ran === "replayed" ? "Already triggered" : ran ? "Triggered ✓" : "Run now"}
        </button>
      </div>
      {actionError && (
        <div className="mb-3 text-[11px] text-destructive border border-destructive/20 bg-destructive/5 rounded-md px-3 py-1.5">
          {actionError}
        </div>
      )}
      <div className="grid grid-cols-2 gap-2.5 max-w-xl">
        {cells.map((c) => (
          <div key={c.k} className="bg-background/40 border border-foreground/8 rounded-lg px-3 py-2.5">
            <div className="text-label font-medium text-muted-foreground-soft mb-1.5">{c.k}</div>
            <div className="text-foreground">{c.v}</div>
          </div>
        ))}
      </div>
    </div>
  )
}
