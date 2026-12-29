"use client"

import { useCallback, useEffect, useEffectEvent, useRef, useState } from "react"
import Link from "next/link"
import { beginRoutineAttempt } from "@/lib/routine-attempts"
import { useRestrictedRun } from "@/hooks/use-restricted-run"
import { apiFetch } from "@/lib/api-fetch"
import { askConfirm } from "@/components/ui/confirm-host"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { ArrowLeft, ChevronRight, Eye, LayoutGrid, Library, Lock, RotateCw } from "lucide-react"
import { ACCESS_RECHECK_MS } from "@/hooks/use-access-mode"
import { useSessionSafe } from "@/hooks/use-auth"
import { AccessNotice, type AccessContext } from "@/components/features/restricted/access-notice"
import { PageNoAccess } from "@/components/layout/page-state"
import { SubBar, SubBarSecondary } from "@/components/layout/sub-bar"
import { RESTRICTED_RUNTIME_MISSING_MESSAGE, RESTRICTED_RUNTIME_UNAVAILABLE, restrictedCatalogFailure, type RestrictedCatalogState } from "@/lib/restricted-catalog"
import { SharedArtifactPreview } from "./shared-artifact-preview"

interface ActionInput { name: string; label?: string; type: string; required: boolean; options?: string[] }
interface ArtifactAction { intent_hash: string; panel_id: string; id: string; label: string; inputs: ActionInput[]; confirm?: { title: string; body: string } }
interface GrantedArtifact { id: string; slug: string; name: string; shared_version?: number; publication?: number; actions: ArtifactAction[] }
interface Invocation extends ArtifactAction { key: string; artifact: GrantedArtifact }


function focusedArtifact(entries: GrantedArtifact[], focus: string | null, byId: boolean) {
  return focus === null ? undefined : entries.find(entry => byId ? entry.id === focus : entry.slug === focus)
}

function actionKey(pageId: string, action: ArtifactAction) {
  return JSON.stringify([pageId, action.panel_id, action.id, action.intent_hash])
}

interface RestrictedArtifactsProps {
  workspaceId: string
  access?: AccessContext
  focus: string | null
  byId?: boolean
  hrefFor: (slug: string) => string
  homeHref: string
}

// A change of account or workspace must discard the previous directory,
// preview and any outstanding request before the new scope can render.
export function RestrictedArtifacts(props: RestrictedArtifactsProps) {
  const { data } = useSessionSafe()
  return <RestrictedCatalog key={JSON.stringify([data?.user.id, props.workspaceId, props.focus, props.byId])} {...props} />
}

// Match both URL shapes against the live catalog first (#5135). The only
// project read uses the ID and pin returned by that catalog.
function RestrictedCatalog({ workspaceId, access, focus, byId = false, hrefFor, homeHref }: RestrictedArtifactsProps) {
  const [catalog, setCatalog] = useState<GrantedArtifact[]>([])
  const [selected, setSelected] = useState("")
  const [values, setValues] = useState<Record<string, string>>({})
  const [error, setError] = useState("")
  const [catalogState, setCatalogState] = useState<RestrictedCatalogState>("loading")
  const [submitting, setSubmitting] = useState(false)
  // Bumped by "Check again" / "Try again" to re-read the catalog.
  const [reload, setReload] = useState(0)
  const receipt = useRestrictedRun(workspaceId, JSON.stringify(["action", focus, byId]), () => {
    setError("This run is no longer available.")
    setReload(n => n + 1)
  })
  const { run, clear } = receipt
  // The frozen request a retry resends, bound to the one action it was built for.
  const request = useRef<{ saved?: Awaited<ReturnType<typeof beginRoutineAttempt>>; action: string; body: string; url: string } | null>(null)
  const scope = JSON.stringify([workspaceId, focus, byId])
  // Late confirmations, submissions and polls belong only to the selection
  // that started them. An unchanged background read keeps that selection.
  const generation = useRef(0)
  useEffect(() => () => { generation.current++ }, [])
  const artifact = focusedArtifact(catalog, focus, byId)
  const actions: Invocation[] = artifact ? artifact.actions.map(action => ({ ...action, artifact, key: actionKey(artifact.id, action) })) : []
  const action = actions.find(item => item.key === selected)

  const selectAction = useCallback((key: string) => {
    generation.current++
    request.current = null
    setSelected(key)
    setValues({})
    clear()
    setError("")
    setSubmitting(false)
  }, [clear])

  // Consult the latest selection even if the request began before the user
  // picked an action. A share may remain after the action itself disappears.
  const applyCatalog = useEffectEvent((entries: GrantedArtifact[]) => {
    const page = focusedArtifact(entries, focus, byId)
    if (selected && !page?.actions.some(item => actionKey(page.id, item) === selected)) selectAction("")
    if (page && !selected && !submitting && !request.current) {
      const restored = receipt.restore(value => page.actions.some(item => actionKey(page.id, item) === value))
      if (restored) setSelected(restored)
    }
    setCatalog(entries)
  })

  const removePin = useCallback((id: string, version: number) => {
    setCatalog(entries => entries.flatMap(entry => {
      if (entry.id !== id || entry.shared_version !== version) return [entry]
      return entry.actions.length ? [{ ...entry, shared_version: undefined }] : []
    }))
  }, [])

  useEffect(() => {
    let activeRead: AbortController | undefined
    const read = async () => {
      activeRead?.abort()
      activeRead = new AbortController()
      const { signal } = activeRead
      try {
        const response = await apiFetch(`/api/v1/workspaces/${requireApiPathSegment(workspaceId)}/restricted-pages?include_shared=true`, { signal, cache: "no-store" })
        if (!response.ok) {
          const failure = await restrictedCatalogFailure(response)
          if (!signal.aborted) { setCatalog([]); setCatalogState(failure) }
          return
        }
        const body = await response.json() as GrantedArtifact[]
        if (signal.aborted) return
        applyCatalog(body.filter(entry => entry.actions.length > 0 || (entry.id && Number.isSafeInteger(entry.shared_version) && (entry.shared_version ?? 0) > 0)))
        setCatalogState(response.headers.get("X-Crewship-Action-Status") === RESTRICTED_RUNTIME_UNAVAILABLE ? "runtime_missing" : "ready")
      } catch {
        if (!signal.aborted) { setCatalog([]); setCatalogState("unavailable") }
      }
    }
    setCatalog([]); setCatalogState("loading")
    void read()
    // Guest sessions have no workspace socket. A revoked grant or a changed
    // pin removes the old preview on the next directory read.
    const refreshVisible = () => { if (document.visibilityState === "visible") void read() }
    const timer = setInterval(refreshVisible, ACCESS_RECHECK_MS)
    document.addEventListener("visibilitychange", refreshVisible)
    return () => {
      activeRead?.abort()
      clearInterval(timer)
      document.removeEventListener("visibilitychange", refreshVisible)
    }
  }, [workspaceId, reload])

  // Explicit navigation starts from a clean form.
  useEffect(() => { selectAction("") }, [scope, selectAction])

  const submit = async () => {
    if (!receipt.user || !action || submitting || receipt.pending) return
    const workspace = workspaceId
    const started = generation.current
    const current = () => generation.current === started
    setSubmitting(true); setError(""); clear()
    try {
      if (request.current && request.current.action !== action.key) request.current = null
      if (!request.current) {
        if (action.confirm && !await askConfirm({ title: action.confirm.title, description: action.confirm.body, confirmLabel: "Run action", cancelLabel: "Cancel" })) return
        if (!current()) return
        const inputs: Record<string, string | number | boolean> = {}
        for (const field of action.inputs) {
          const value = values[field.name] ?? ""
          if (!value && !field.required) continue
          if (field.type === "number") { const n = Number(value); if (!value || !Number.isFinite(n)) throw new Error(`${field.name} requires a number.`); inputs[field.name] = n }
          else if (field.type === "boolean") { if (!["true", "false"].includes(value)) throw new Error(`${field.name} requires true or false.`); inputs[field.name] = value === "true" }
          else { if (!value && field.required) throw new Error(`${field.name} is required.`); inputs[field.name] = value }
        }
        const path = `/api/v1/pages/${requireApiPathSegment(action.artifact.slug)}`
        const target = `${requireApiPathSegment(action.panel_id)}/${requireApiPathSegment(action.id)}`
        const published = !!action.artifact.publication
        request.current = { action: action.key, url: (published ? `${path}/application/actions/${target}` : `${path}/panels/${requireApiPathSegment(action.panel_id)}/actions/${requireApiPathSegment(action.id)}`) + `?workspace_id=${encodeURIComponent(workspace)}`, body: JSON.stringify(published ? { inputs, publication: action.artifact.publication, expected_intent_hash: action.intent_hash } : { inputs, expected_intent_hash: action.intent_hash }) }
      }
      const attempt = request.current
      const url = attempt.url
      const saved = attempt.saved ??= await beginRoutineAttempt(receipt.user, url, attempt.action, attempt.body)
      if (!current()) return
      const response = await apiFetch(url, { method: "POST", headers: { "Content-Type": "application/json", "Idempotency-Key": saved.key }, body: attempt.body })
      if (!current()) return
      if (response.status === 404) {
        saved.finish()
        request.current = null
        setReload(n => n + 1)
        throw new Error("This action is no longer available.")
      }
      const body = await response.json().catch(() => { throw new TypeError() })
      if (!current()) return
      if (response.status >= 500 || response.status === 408) throw new TypeError()
      if (!response.ok) { saved.finish(); request.current = null; throw new Error(body.error ?? "Action unavailable.") }
      receipt.accept(attempt.action, { run_id: body.run_id, status: body.status, step_outputs: {} })
      saved.finish()
      request.current = null
    } catch (cause) {
      if (current()) setError(cause instanceof TypeError ? "Could not confirm the outcome. Retry sends the same request ID." : cause instanceof Error ? cause.message : "Action unavailable.")
    } finally { if (current()) setSubmitting(false) }
  }

  const active = submitting || receipt.pending
  const locked = active || !!request.current
  const shared = catalog.filter(entry => entry.shared_version)
  const actionable = catalog.filter(entry => entry.actions.length)
  const actionCount = catalog.reduce((sum, entry) => sum + entry.actions.length, 0)
  const summary = [
    shared.length ? `${shared.length} shared` : "",
    actionCount ? `${actionCount} ${actionCount === 1 ? "action" : "actions"} available to you` : "",
  ].filter(Boolean).join(" · ")
  // Unknown to the catalog: the same gate as any address outside the access, never the slug or a name.
  if (focus !== null && catalogState === "ready" && !artifact) return <RestrictedArtifactGate homeHref={homeHref} />
  const missingActions = catalogState === "runtime_missing"
  const runtimeNotice = missingActions && (catalog.length === 0 || (focus !== null && !artifact))
  const catalogFailed = runtimeNotice || catalogState === "unavailable"
  const notice = catalogFailed || (catalogState === "ready" && catalog.length === 0)
  const reloadCatalog = () => {
    // A failed catalog read says nothing about a pending submission. Keep its
    // request ID until applyCatalog can check the action against fresh grants.
    if (!locked) selectAction("")
    setReload(n => n + 1)
  }
  return <div className="flex h-app-content flex-col bg-background">
    <SubBar icon={Library} title="Artifacts" ariaLabel="Artifacts" description={summary || "Restricted access"} actions={<SubBarSecondary icon={RotateCw} disabled={catalogState === "loading" || (locked && !catalogFailed)} onClick={reloadCatalog}>Check again</SubBarSecondary>} />
    <div className="min-h-0 flex-1 overflow-auto p-4">
    <div className={notice ? "space-y-5" : "mx-auto grid w-full max-w-5xl content-start gap-6"}>
    {receipt.interrupted && <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
      <span>We couldn’t check the result. Your run may still be active.</span>
      <Button type="button" className="coarse:min-h-[44px]" onClick={receipt.check}>Check status</Button>
    </div>}
    {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
    {missingActions && !runtimeNotice && <p role="status" className="text-sm text-muted-foreground">{RESTRICTED_RUNTIME_MISSING_MESSAGE}</p>}
    {runtimeNotice && catalog.length > 0 && <Link href={homeHref} className="inline-flex items-center gap-1 text-sm text-primary-hover hover:underline coarse:min-h-[44px]"><ArrowLeft aria-hidden className="size-3.5" />All artifacts</Link>}
    {catalogState === "loading" ? <p>Loading artifacts…</p>
      : runtimeNotice ? <AccessNotice kind="not-installed" title="Private artifact actions aren’t set up here" description={RESTRICTED_RUNTIME_MISSING_MESSAGE} context={access} current="pages" />
      : catalogState === "unavailable" ? <AccessNotice kind="unavailable" title="Artifacts unavailable." description="Your shared artifacts could not be loaded." context={access} current="pages" onRetry={reloadCatalog} />
      : catalog.length === 0 ? <AccessNotice kind="no-access" title="No artifacts shared with you yet" description="Artifacts and actions shared with you in this workspace will appear here." context={access} current="pages" />
      : artifact ? <section aria-labelledby="restricted-artifact-heading" className="mx-auto grid w-full min-w-0 gap-4">
        <div>
          {locked
            ? <span aria-disabled="true" className="inline-flex items-center gap-1 text-sm text-muted-foreground"><ArrowLeft aria-hidden className="size-3.5" />All artifacts</span>
            : <Link href={homeHref} className="inline-flex items-center gap-1 text-sm text-primary-hover hover:underline coarse:min-h-[44px]"><ArrowLeft aria-hidden className="size-3.5" />All artifacts</Link>}
        </div>
        <h2 id="restricted-artifact-heading" className="wrap-anywhere text-base font-semibold">{artifact.name}</h2>
        {artifact.shared_version && <SharedArtifactPreview key={JSON.stringify([artifact.id, artifact.shared_version])} workspaceId={workspaceId} id={artifact.id} name={artifact.name} version={artifact.shared_version} onDenied={removePin} />}
        {artifact.actions.length > 0 && <>
        <p className="text-sm text-muted-foreground">Run a declared action. Its results are visible to you.</p>
        <label className="block space-y-2"><span>Action</span><select aria-label="Action" className="min-h-10 w-full rounded-md border bg-background p-2 coarse:min-h-[44px]" value={selected} disabled={locked} onChange={event => selectAction(event.target.value)}><option value="">Choose an action</option>{actions.map(item => <option key={item.key} value={item.key}>{item.label}</option>)}</select></label>
        {action && <form className="space-y-4" onSubmit={event => { event.preventDefault(); void submit() }}>
          {action.inputs.map(field => <label key={field.name} className="block space-y-2"><span>{field.label ?? field.name}{field.required ? " (required)" : ""}</span>{field.type === "select" ? <select aria-label={field.name} disabled={locked} value={values[field.name] ?? ""} className="min-h-10 w-full rounded-md border bg-background p-2 coarse:min-h-[44px]" onChange={event => setValues(current => ({ ...current, [field.name]: event.target.value }))}><option value="">Choose a value</option>{field.options?.map(value => <option key={value} value={value}>{value}</option>)}</select> : field.type === "textarea" ? <textarea aria-label={field.name} disabled={locked} value={values[field.name] ?? ""} className="min-h-24 w-full rounded-md border bg-background p-2" onChange={event => setValues(current => ({ ...current, [field.name]: event.target.value }))} /> : <Input aria-label={field.name} disabled={locked} value={values[field.name] ?? ""} onChange={event => setValues(current => ({ ...current, [field.name]: event.target.value }))} />}</label>)}
          <Button type="submit" disabled={active || !receipt.user}>{submitting ? "Submitting…" : request.current ? "Retry request" : "Run action"}</Button>
        </form>}
        {action && run && <section className="space-y-3" aria-live="polite"><p>Status: {run.status === "needs_reconciliation" ? "Needs review" : run.status}</p>{run.status === "needs_reconciliation" && <p className="text-sm text-muted-foreground">An administrator must review this run’s outcome. It will not run again automatically.</p>}{Object.entries(run.step_outputs).map(([step, output]) => <div key={step}><h3 className="text-sm font-medium">{step}</h3><pre className="max-h-96 overflow-auto whitespace-pre-wrap rounded bg-muted p-3 text-sm">{output}</pre></div>)}</section>}
        </>}
      </section>
      : <>
        <h1 className="sr-only">Artifacts</h1>
        {shared.length > 0 && <section aria-labelledby="restricted-shares-heading" className="grid min-w-0 gap-3">
          <h2 id="restricted-shares-heading" className="text-base font-semibold">Shared with me</h2>
          <ul className="divide-y overflow-hidden rounded-card border bg-card">
            {shared.map(entry => <li key={entry.id}>
              <Link href={`/artifacts/${encodeURIComponent(entry.id)}?workspace_id=${encodeURIComponent(workspaceId)}`} className="flex coarse:min-h-[44px] items-center gap-3 px-3 py-3 hover:bg-muted focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary">
                <span aria-hidden className="icon-tile grid size-8 shrink-0 place-items-center rounded-md"><Eye className="size-4" /></span>
                <span className="grid min-w-0 flex-1 gap-0.5 sm:flex sm:items-baseline sm:justify-between sm:gap-4">
                  <b className="truncate text-sm font-semibold">{entry.name}</b>
                  <small className="shrink-0 text-xs text-muted-foreground">Read only · Version {entry.shared_version}</small>
                </span>
                <ChevronRight aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />
              </Link>
            </li>)}
          </ul>
        </section>}
        {actionable.length > 0 && <section aria-labelledby="restricted-home-heading" className="grid gap-3">
        <div className="grid gap-1">
          <h2 id="restricted-home-heading" className="flex items-baseline gap-2 text-base font-semibold">{shared.length ? "Available actions" : "Shared with you"} <span className="font-mono text-sm font-normal text-muted-foreground">{actionable.length}</span></h2>
          <p className="text-xs text-muted-foreground">Open an artifact to run one of its declared actions. Its results are visible to you.</p>
        </div>
        <ul className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,250px),1fr))] gap-2.5">
          {actionable.map(entry => <li key={entry.slug} className="min-w-0">
            <Link href={hrefFor(entry.slug)} className="flex w-full min-w-0 items-center gap-3 rounded-card border bg-card px-3 py-2.5 text-left transition-colors hover:border-foreground/20 focus-visible:outline-2 focus-visible:outline-primary coarse:min-h-[44px]">
              <span aria-hidden className="icon-tile grid size-8 shrink-0 place-items-center rounded-md"><LayoutGrid className="size-4" /></span>
              <span className="grid min-w-0 flex-1">
                <b className="truncate text-sm font-semibold">{entry.name}</b>
                <small className="truncate text-xs text-muted-foreground">{entry.actions.length} {entry.actions.length === 1 ? "action" : "actions"}</small>
              </span>
              <ChevronRight aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />
            </Link>
          </li>)}
        </ul>
        </section>}
      </>}
    </div>
    </div>
  </div>
}

/** An artifact address outside a restricted member's access: the screen's name, one sentence and one way on, never the artifact's name. */
export function RestrictedArtifactGate({ homeHref }: { homeHref: string }) {
  return <div role="status" className="flex min-h-full flex-col bg-background">
    <SubBar icon={Lock} title="Artifacts" description="Outside your access" ariaLabel="Artifacts" />
    <PageNoAccess
      area="Artifacts"
      title="This artifact isn’t part of your access"
      description="Check your workspace or ask the sender for a link you can open."
      primary={{ label: "Go to Artifacts", href: homeHref }}
    />
  </div>
}
