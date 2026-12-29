"use client"

import { useEffect, useEffectEvent, useRef, useState } from "react"
import { beginRoutineAttempt } from "@/lib/routine-attempts"
import { useRestrictedRun } from "@/hooks/use-restricted-run"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Workflow, RotateCw } from "lucide-react"
import { AccessNotice, type AccessContext } from "@/components/features/restricted/access-notice"
import { SubBar, SubBarSecondary } from "@/components/layout/sub-bar"
import { StatusPill } from "@/components/ui/status-pill"
import { cn } from "@/lib/utils"
import { RESTRICTED_RUNTIME_MISSING_MESSAGE, restrictedCatalogFailure, type RestrictedCatalogState } from "@/lib/restricted-catalog"

import { RestrictedRoutineDefinitions } from "./restricted-routine-definitions"

interface RoutineInput { name: string; type: string; required: boolean }
interface Routine { slug: string; name: string; definition_hash: string; execution_hash: string; inputs: RoutineInput[] }


interface Props { workspaceId: string; access?: AccessContext }

export function RestrictedRoutines(props: Props) {
  const { data } = useSessionSafe()
  return <RoutineCatalog key={JSON.stringify([data?.user.id, props.workspaceId])} {...props} />
}

function RoutineCatalog({ workspaceId, access }: Props) {
  const [catalog, setCatalog] = useState<Routine[]>([])
  const [selected, setSelected] = useState("")
  const [values, setValues] = useState<Record<string, string>>({})
  const [error, setError] = useState("")
  const [catalogState, setCatalogState] = useState<RestrictedCatalogState>("loading")
  const [submitting, setSubmitting] = useState(false)
  // Bumped by "Check again" / "Try again" to re-read the catalog.
  const [reload, setReload] = useState(0)
  const receipt = useRestrictedRun(workspaceId, "routine", () => {
    setError("This run is no longer available.")
    setReload(n => n + 1)
  })
  const { run, clear } = receipt
  const request = useRef<{ saved?: Awaited<ReturnType<typeof beginRoutineAttempt>>; body: string; slug: string } | null>(null)
  const owner = useRef(workspaceId)
  useEffect(() => { owner.current = workspaceId; return () => { owner.current = "" } }, [workspaceId])
  const routine = catalog.find(item => item.slug === selected)

  const restoreRun = useEffectEvent((entries: Routine[]) => {
    const slug = receipt.restore(value => entries.some(entry => entry.slug === value))
    if (slug) setSelected(slug)
  })

  useEffect(() => {
    const controller = new AbortController()
    setCatalog([]); setSelected(""); setValues({}); clear(); setCatalogState("loading"); request.current = null
    void Promise.resolve().then(() => apiFetch(`/api/v1/workspaces/${requireApiPathSegment(workspaceId)}/restricted-routines`, { signal: controller.signal })).then(async response => {
      if (!response.ok) { const failure = await restrictedCatalogFailure(response); if (!controller.signal.aborted) setCatalogState(failure); return }
      const body = await response.json() as Routine[]
      if (!controller.signal.aborted) { setCatalog(body); restoreRun(body); setCatalogState("ready") }
    }).catch(() => { if (!controller.signal.aborted) setCatalogState("unavailable") })
    return () => controller.abort()
  }, [workspaceId, reload, clear])

  const submit = async () => {
    if (!receipt.user || !routine || submitting || receipt.pending) return
    const workspace = workspaceId
    setSubmitting(true); setError(""); clear()
    try {
      if (!request.current) {
        const inputs: Record<string, string | number | boolean> = {}
        for (const field of routine.inputs) {
          const value = values[field.name] ?? ""
          if (!value && !field.required) continue
          if (field.type === "number") { const n = Number(value); if (!value || !Number.isFinite(n)) throw new Error(`${field.name} requires a number.`); inputs[field.name] = n }
          else if (field.type === "boolean") { if (!["true", "false"].includes(value)) throw new Error(`${field.name} requires true or false.`); inputs[field.name] = value === "true" }
          else { if (!value && field.required) throw new Error(`${field.name} is required.`); inputs[field.name] = value }
        }
        request.current = { slug: routine.slug, body: JSON.stringify({ inputs, expected_definition_hash: routine.definition_hash, expected_execution_hash: routine.execution_hash }) }
      }
      const attempt = request.current
      const url = `/api/v1/workspaces/${requireApiPathSegment(workspace)}/pipelines/${requireApiPathSegment(attempt.slug)}/run`
      const saved = attempt.saved ??= await beginRoutineAttempt(receipt.user, url, "guest-routine", attempt.body)
      if (owner.current !== workspace) return
      const response = await apiFetch(url, { method: "POST", headers: { "Content-Type": "application/json", Prefer: "respond-async", "Idempotency-Key": saved.key }, body: attempt.body })
      if (owner.current !== workspace) return
      if (response.status === 404) {
        saved.finish()
        request.current = null
        setReload(n => n + 1)
        throw new Error("This action is no longer available.")
      }
      const body = await response.json().catch(() => { throw new TypeError() })
      if (owner.current !== workspace) return
      if (response.status >= 500 || response.status === 408) throw new TypeError()
      if (!response.ok) { saved.finish(); request.current = null; throw new Error(body.error ?? "Routine unavailable.") }
      receipt.accept(attempt.slug, { run_id: body.run_id, status: body.status, step_outputs: {} })
      saved.finish()
      request.current = null
    } catch (cause) {
      if (owner.current === workspace) setError(cause instanceof TypeError ? "Could not confirm the outcome. Retry sends the same request ID." : cause instanceof Error ? cause.message : "Routine unavailable.")
    } finally { if (owner.current === workspace) setSubmitting(false) }
  }
  const active = submitting || receipt.pending
  const notice = catalogState === "runtime_missing" || catalogState === "unavailable" || (catalogState === "ready" && catalog.length === 0)
  return <div className="flex h-app-content flex-col bg-background">
    <SubBar icon={Workflow} title="Private routines" ariaLabel="Private routines" description={catalogState === "ready" ? `${catalog.length} available to you` : "Restricted access"} actions={<SubBarSecondary icon={RotateCw} disabled={catalogState === "loading" || active || !!request.current} onClick={() => { setError(""); setReload(n => n + 1) }}>Check again</SubBarSecondary>} />
    <div className="min-h-0 flex-1 overflow-auto p-4">
    <div className={notice ? "space-y-5" : "mx-auto w-full max-w-3xl space-y-5"}>
    <RestrictedRoutineDefinitions key={workspaceId} workspaceId={workspaceId} />
    {!notice && <p className="text-sm text-muted-foreground">Run an allowed routine. Its results are visible to you.</p>}
    {receipt.interrupted && <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
      <span>We couldn’t check the result. Your run may still be active.</span>
      <Button type="button" className="coarse:min-h-[44px]" onClick={receipt.check}>Check status</Button>
    </div>}
    {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
    {catalogState === "loading" ? <p role="status" className="text-sm text-muted-foreground">Loading routines…</p> : catalogState === "runtime_missing" ? <AccessNotice kind="not-installed" title="Routine execution isn't set up here" description={RESTRICTED_RUNTIME_MISSING_MESSAGE} context={access} current="routines" /> : catalogState === "unavailable" ? <AccessNotice kind="unavailable" title="Routine catalog unavailable." description="The list of what you can run could not be loaded." context={access} current="routines" onRetry={() => setReload(n => n + 1)} /> : catalog.length === 0 ? <AccessNotice kind="no-access" title="No executable routines shared with you yet" description="No routines can currently be run with your access. Shared definitions appear above." context={access} current="routines" /> : <>
      {/* One row per routine you may run, instead of a native select. */}
      <div role="radiogroup" aria-label="Routine" className="flex flex-col divide-y divide-hairline overflow-hidden rounded-card border border-hairline bg-card">
        {catalog.map(item => {
          const on = item.slug === selected
          return <button key={item.slug} type="button" role="radio" aria-checked={on} disabled={active || !!request.current} onClick={() => { setSelected(item.slug); setValues({}); clear(); setError("") }} className={cn("flex min-h-11 coarse:min-h-[44px] items-center gap-3 px-4 py-2 text-left text-sm transition-colors disabled:opacity-60", on ? "bg-primary/10" : "hover:bg-foreground/[0.03]")}>
            <Workflow className="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 flex-1 truncate font-medium">{item.name}</span>
            <span className="text-xs text-muted-foreground">{item.inputs.length ? `${item.inputs.length} ${item.inputs.length === 1 ? "input" : "inputs"}` : "no inputs"}</span>
          </button>
        })}
      </div>
      {routine && <form className="flex flex-col gap-4 rounded-card border border-hairline bg-card p-4" onSubmit={event => { event.preventDefault(); void submit() }}>
        {routine.inputs.map(field => <label key={field.name} className="flex flex-col gap-1.5 text-sm"><span className="text-xs font-medium text-muted-foreground">{field.name}{field.required ? " (required)" : ""}</span><Input aria-label={field.name} disabled={active || !!request.current} value={values[field.name] ?? ""} onChange={event => setValues(current => ({ ...current, [field.name]: event.target.value }))} /></label>)}
        <Button type="submit" className="w-fit coarse:h-[44px]" disabled={active || !receipt.user}>{submitting ? "Submitting…" : request.current ? "Retry request" : "Run routine"}</Button>
      </form>}
    </>}
    {run && <section className="space-y-3" aria-live="polite"><p className="flex items-center gap-2 text-sm"><span className="text-muted-foreground">Status</span><StatusPill status={run.status === "needs_reconciliation" ? "NEEDS_REVIEW" : run.status} label={run.status === "needs_reconciliation" ? "Needs review" : undefined} /></p>{run.status === "needs_reconciliation" && <p className="text-sm text-muted-foreground">An administrator must review this run’s outcome. It will not run again automatically.</p>}{Object.entries(run.step_outputs).map(([step, output]) => <div key={step}><h2 className="text-sm font-medium">{step}</h2><pre className="max-h-96 overflow-auto whitespace-pre-wrap rounded bg-muted p-3 text-sm">{output}</pre></div>)}</section>}
    </div>
    </div>
  </div>
}
