"use client"

import Link from "next/link"
import { useCallback, useEffect, useRef, useState } from "react"
import { toast } from "@/lib/toast"
import {
  AlertTriangle, Check, Circle, Loader2, Package, Play, RotateCcw, Terminal, X,
} from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import { redactSecrets } from "@/lib/utils/log-format"
import { cn } from "@/lib/utils"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import {
  useProvisioningStatus,
  reasonLabel,
  type ProvisionStepState,
  type ProvisioningCrewState,
} from "@/hooks/use-provisioning-status"
import { useAbilities } from "@/hooks/use-abilities"
import { apiFetch } from "@/lib/api-fetch"
import { isManagerTier } from "@/lib/permissions/tiers"

// Provisioning UI extracted from app-toolbar.tsx — the badge popover
// driving Build now / Retry / Restart agents from the global toolbar,
// plus its row, checklist, status dot, and feature-chip helpers.

/**
 * The crews whose image wants a person: build pending, building, failed,
 * built but agents still on the old image (waiting for an explicit Restart),
 * or a just-finished build whose summary is still lingering. Acknowledged and
 * clean crews are left out so the list always matches the count.
 */
export function provisioningNeedingAttention(provisioning: ReturnType<typeof useProvisioningStatus>) {
  return provisioning.detail.filter((d) => {
    if (d.acknowledged) return false
    if (d.status === "needs_provision" || d.status === "running" || d.status === "failed") return true
    if (d.status === "completed" && (d.agentsPendingRestart ?? 0) > 0) return true
    if (d.recent) return true
    return false
  })
}

/** "2 need rebuild", "1 build failed", "Building 1…" — what the builds want. */
export function provisioningSummary(provisioning: ReturnType<typeof useProvisioningStatus>): string {
  if (provisioning.failed > 0) return `${provisioning.failed} build${provisioning.failed > 1 ? "s" : ""} failed`
  if (provisioning.building > 0) return `Building ${provisioning.building}…`
  if (provisioning.needsProvision > 0) return `${provisioning.needsProvision} need${provisioning.needsProvision > 1 ? "" : "s"} rebuild`
  if (provisioning.pendingRestart > 0) return `${provisioning.pendingRestart} need${provisioning.pendingRestart > 1 ? "" : "s"} restart`
  if (provisioning.recentlyCompleted > 0) return `Built ${provisioning.recentlyCompleted}`
  return ""
}

/** The container-builds list with its Build / Retry / Restart actions. */
export function ProvisioningPanel({
  provisioning,
  workspaceId,
  onNavigate,
}: {
  provisioning: ReturnType<typeof useProvisioningStatus>
  workspaceId: string | null
  onNavigate: () => void
}) {
  const unhealthy = provisioningNeedingAttention(provisioning)
  const canBuild = isManagerTier(useAbilities().role)
  return (
    <>
      <div className="px-3 py-2 border-b text-xs font-semibold flex items-center gap-2">
        <Package className="h-3.5 w-3.5 text-muted-foreground" />
        Container builds
      </div>
      <ul className="divide-y max-h-[480px] overflow-y-auto">
        {unhealthy.map((d) => (
          <ProvisioningRow
            key={d.id}
            crew={d}
            workspaceId={workspaceId}
            onNavigate={onNavigate}
            onAcknowledge={() => provisioning.acknowledge(d.id)}
          />
        ))}
      </ul>
      <div className="px-3 py-2 border-t bg-muted/30 text-[10px] text-muted-foreground">
        {canBuild
          ? "Build button kicks off provisioning here — no need to open the crew."
          : "A workspace owner, admin or manager can build an image or restart its agents."}
      </div>
    </>
  )
}

function ProvisioningBadge({
  provisioning,
  workspaceId,
}: {
  provisioning: ReturnType<typeof useProvisioningStatus>
  workspaceId: string | null
}) {
  const [open, setOpen] = useState(false)
  if (provisioning.total === 0) return null

  // Tone priority: a failure dominates; an in-flight or pending build is amber;
  // a purely just-finished build (lingering) is a calm emerald "ready".
  const onlyRecent = provisioning.failed === 0 && provisioning.building === 0
    && provisioning.needsProvision === 0 && provisioning.pendingRestart === 0
    && provisioning.recentlyCompleted > 0
  const tone = provisioning.failed > 0 ? "red" : onlyRecent ? "emerald" : "amber"
  // Dark tints sit at /20, not /30: the badge text is text-micro (11px — too
  // small for the 3:1 large-text bracket), and destructive-on-destructive/30
  // and warn-on-warn/30 measure 4.27:1 / 4.01:1, under the 4.5:1 wcag2aa floor
  // the a11y scan enforces. /20 keeps the same tokens and measures 5.19:1 /
  // 4.79:1 (#1617).
  const colors = tone === "red"
    ? { bg: "bg-destructive dark:bg-destructive/20 border-destructive dark:border-destructive", text: "text-destructive dark:text-destructive", icon: "text-destructive" }
    : tone === "emerald"
      ? { bg: "bg-success dark:bg-success/20 border-success dark:border-success", text: "text-success dark:text-success", icon: "text-success" }
      : { bg: "bg-warn dark:bg-warn/20 border-warn dark:border-warn", text: "text-warn dark:text-warn", icon: "text-warn" }

  const verbalize = () => {
    if (provisioning.failed > 0) return `${provisioning.failed} build${provisioning.failed > 1 ? "s" : ""} failed`
    if (provisioning.building > 0) return `Building ${provisioning.building}…`
    if (provisioning.needsProvision > 0) return `${provisioning.needsProvision} need${provisioning.needsProvision > 1 ? "" : "s"} rebuild`
    if (provisioning.pendingRestart > 0) return `${provisioning.pendingRestart} need${provisioning.pendingRestart > 1 ? "" : "s"} restart`
    if (provisioning.recentlyCompleted > 0) return `Built ${provisioning.recentlyCompleted}`
    return ""
  }
  const Icon = provisioning.building > 0
    ? Loader2
    : provisioning.failed > 0
      ? AlertTriangle
      : onlyRecent
        ? Check
        : Package
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          aria-label={`Crew images: ${verbalize()}`}
          className={`flex items-center gap-1.5 px-2.5 py-1 rounded-full border transition-all hover:brightness-95 ${colors.bg}`}
        >
          <Icon className={`h-3 w-3 ${colors.icon} ${provisioning.building > 0 ? "animate-spin" : ""}`} />
          <span className={`text-micro font-medium ${colors.text}`}>{verbalize()}</span>
        </button>
      </PopoverTrigger>
      <PopoverContent align="start" sideOffset={8} className="w-[min(420px,calc(100vw-2rem))] p-0 overflow-hidden">
        <ProvisioningPanel provisioning={provisioning} workspaceId={workspaceId} onNavigate={() => setOpen(false)} />
      </PopoverContent>
    </Popover>
  )
}

/**
 * One row in the provisioning popover. Renders state-specific content
 * (Build / progress / Retry) inline so the user can act without navigating.
 *
 * The crew name remains a Link to the canvas because the canvas still
 * shows the full ProvisioningBanner with raw error logs and the
 * Settings tab — the popover is the *primary* surface for the action,
 * not the only place to see context.
 */

function ProvisioningRow({
  crew,
  workspaceId,
  onNavigate,
  onAcknowledge,
}: {
  crew: ReturnType<typeof useProvisioningStatus>["detail"][number]
  workspaceId: string | null
  onNavigate: () => void
  onAcknowledge?: () => void
}) {
  // Build, Retry and Restart agents all ask the server for the same role.
  const canBuild = isManagerTier(useAbilities().role)
  const [busy, setBusy] = useState(false)
  const scopeRef = useRef<AbortController | null>(null)
  useEffect(() => {
    const scope = new AbortController()
    scopeRef.current = scope
    setBusy(false)
    return () => scope.abort()
  }, [workspaceId, crew.id])
  const pendingRestart = crew.agentsPendingRestart ?? 0
  const isPendingRestart = crew.status === "completed" && pendingRestart > 0

  const perform = useCallback(async (action: "build" | "restart") => {
    const scope = scopeRef.current
    if (!workspaceId || !scope || scope.signal.aborted || busy) return
    setBusy(true)
    const restarting = action === "restart"
    try {
      const r = await apiFetch(
        `/api/v1/crews/${encodeURIComponent(crew.id)}/${restarting ? "restart-agents" : "provision"}?workspace_id=${encodeURIComponent(workspaceId)}`,
        { method: "POST", signal: scope.signal },
      )
      if (scope.signal.aborted) return
      if (!r.ok) {
        const text = await r.text()
        if (!scope.signal.aborted) toast.error(`${restarting ? "Restart failed" : "Build failed to start"}: ${text.slice(0, 200)}`)
      } else if (restarting) {
        const data = (await r.json().catch(() => ({}))) as { restarted?: number }
        if (!scope.signal.aborted) toast.success(`${data.restarted ?? 0} agent${data.restarted === 1 ? "" : "s"} restarted in ${crew.name}`)
      } else {
        toast.success(`Building ${crew.name}…`)
      }
    } catch (err) {
      if (!scope.signal.aborted) toast.error(`${restarting ? "Restart failed" : "Build failed"}: ${err instanceof Error ? err.message : String(err)}`)
    } finally {
      if (!scope.signal.aborted) setBusy(false)
    }
  }, [busy, crew.id, crew.name, workspaceId])

  // A lingering completed recent on an otherwise-clean crew shows "ready · built
  // 34s ago" so even a sub-minute build is visible after the fact.
  const recentCompleted = crew.status !== "failed" && crew.recent?.outcome === "completed"
  const statusLabel = isPendingRestart
    ? "ready · restart agents"
    : crew.status === "needs_provision"
      ? "needs rebuild"
      : recentCompleted && crew.recent
        ? `ready · built ${formatProvisionAgo(crew.recent.at)}`
        : crew.status

  return (
    <li className="px-3 py-2.5">
      <div className="flex items-center gap-2 mb-1.5">
        <ProvisioningStatusDot status={crew.status} recent={crew.recent?.outcome} />
        <Link
          href={`/crews?crew=${encodeURIComponent(crew.slug)}`}
          onClick={onNavigate}
          className="text-sm font-medium truncate flex-1 hover:text-foreground transition-colors"
        >
          {crew.name}
        </Link>
        <span className={`text-[10px] shrink-0 ${recentCompleted ? "text-success" : "text-muted-foreground"}`}>
          {statusLabel}
        </span>
        {(recentCompleted || crew.status === "failed") && onAcknowledge && (
          <button
            type="button"
            onClick={onAcknowledge}
            aria-label="Dismiss"
            title="Dismiss"
            className="shrink-0 -mr-1 p-0.5 rounded text-muted-foreground hover:text-foreground hover:bg-muted/60 transition-colors"
          >
            <X className="h-3 w-3" />
          </button>
        )}
      </div>

      {/* Active step at feature granularity — "Building image · installing ansible". */}
      {crew.status === "running" && crew.activeFeature && (
        <div className="ml-4 mb-1 text-[11px] text-foreground flex items-center gap-1.5">
          <Spinner className="h-3 w-3 shrink-0 text-primary" />
          <span className="truncate">
            Building image · installing <span className="font-medium">{crew.activeFeature}</span>
          </span>
        </div>
      )}

      {/* ONE coherent step list: prefer the richer provision.event feed, fall
          back to the coarse provision.started plan, then a bare spinner. */}
      {crew.status === "running" && crew.eventSteps && crew.eventSteps.length > 0 ? (
        <ProvisioningEventSteps steps={crew.eventSteps} />
      ) : crew.status === "running" && crew.steps && crew.steps.length > 0 ? (
        <ProvisioningChecklist steps={crew.steps} active={crew.step ?? 0} message={crew.message} />
      ) : crew.status === "running" && crew.total ? (
        // Fallback for the brief window between provision.started and the
        // first progress event, or for older backends that don't emit a
        // plan: a single-line spinner with whatever message we have.
        <div className="ml-4 text-[11px] text-muted-foreground flex items-center gap-2">
          <Spinner className="h-3 w-3 shrink-0" />
          <span className="truncate">{crew.message ?? "Building image…"}</span>
          <span className="tabular-nums shrink-0 text-muted-foreground">
            {crew.step ?? 0}/{crew.total}
          </span>
        </div>
      ) : null}

      {crew.status === "failed" && (
        <ProvisioningFailure crew={crew} />
      )}

      {recentCompleted && crew.recent && <RecentBuildSummary recent={crew.recent} />}

      {/* Live build log while running, surfaced on demand. */}
      {crew.status === "running" && crew.logTail && crew.logTail.length > 0 && (
        <ProvisioningBuildLog lines={crew.logTail} label="build log" />
      )}

      {crew.featureIds.length > 0 && crew.status !== "running" && !recentCompleted && (
        <div className="flex items-center gap-1 ml-4 mt-1.5 flex-wrap">
          {crew.featureIds.map((fid) => (
            <FeatureChip key={fid} featureRef={fid} resolved={crew.resolvedFeatures?.[fid]} />
          ))}
        </div>
      )}

      {isPendingRestart && (
        <div className="ml-4 mt-1 text-[11px] text-muted-foreground">
          {pendingRestart} agent{pendingRestart === 1 ? "" : "s"} on old image
        </div>
      )}

      {canBuild && (crew.status === "needs_provision" || crew.status === "failed" || isPendingRestart) && (
        <div className="flex justify-end mt-2">
          <button
            type="button"
            onClick={() => void perform(isPendingRestart ? "restart" : "build")}
            disabled={busy || !workspaceId}
            className={`text-xs px-2.5 py-1 rounded border flex items-center gap-1.5 transition-colors ${
              crew.status === "failed"
                ? "bg-destructive/15 hover:bg-destructive/25 text-destructive border-destructive/40"
                : isPendingRestart
                  ? "bg-success/15 hover:bg-success/25 text-success border-success/40"
                  : "bg-warn/20 hover:bg-warn/30 text-warn border-warn/40"
            } disabled:opacity-50 disabled:cursor-not-allowed`}
          >
            {busy ? (
              <Spinner className="h-3 w-3" />
            ) : crew.status === "failed" ? (
              <RotateCcw className="h-3 w-3" />
            ) : isPendingRestart ? (
              <RotateCcw className="h-3 w-3" />
            ) : (
              <Play className="h-3 w-3" />
            )}
            {busy
              ? "Starting…"
              : crew.status === "failed"
                ? "Retry"
                : isPendingRestart
                  ? "Restart agents"
                  : "Build now"}
          </button>
        </div>
      )}
    </li>
  )
}

/**
 * Per-build checklist rendered inside a popover row. Three visual states
 * per step (matching how a user thinks about the build):
 *   - done    → faint, with checkmark
 *   - active  → bold, with spinner
 *   - pending → muted, with empty circle
 *
 * `active` is 1-based (the next step to run = current). When active equals
 * steps.length the build is on its last step. After completion the row
 * mounts as `completed` (no checklist), so we don't have to handle "all
 * done" inside the running view.
 */

function ProvisioningChecklist({
  steps,
  active,
  message,
}: {
  steps: string[]
  active: number
  message?: string
}) {
  // The emit message exactly matches a plan entry — we use that to find
  // the active row even if `active` (the index) lags a tick. Falls back
  // to `active - 1` when message is missing.
  let activeIdx = active > 0 ? active - 1 : -1
  if (message) {
    const messageIdx = steps.indexOf(message)
    if (messageIdx >= 0) activeIdx = messageIdx
  }

  // Render order: active first, completed steps stacking below it
  // (most recently completed nearest the active row), then pending
  // steps. Earlier the order was plan-sequence which pushed the
  // currently-installing line below a long list of green checkmarks
  // — by the time PHP was building, the user had to scroll past nine
  // completed rows to see what was actually happening.
  type Row = { label: string; planIdx: number; state: "active" | "done" | "pending" }
  const rows: Row[] = steps.map((label, i) => ({
    label,
    planIdx: i,
    state: i < activeIdx ? "done" : i === activeIdx ? "active" : "pending",
  }))
  const ordered: Row[] = [
    ...rows.filter((r) => r.state === "active"),
    // Most recently completed first so the eye lands on the freshest
    // result without scanning the whole green stack.
    ...rows.filter((r) => r.state === "done").slice().reverse(),
    ...rows.filter((r) => r.state === "pending"),
  ]

  return (
    <ol className="ml-1 mt-1 space-y-1 max-h-[180px] overflow-y-auto">
      {ordered.map((row) => (
        <li
          key={row.planIdx}
          className={`flex items-center gap-2 text-[11px] ${
            row.state === "done"
              ? "text-muted-foreground"
              : row.state === "active"
                ? "text-foreground font-medium"
                : "text-muted-foreground-soft"
          }`}
        >
          <span className="w-3 h-3 shrink-0 flex items-center justify-center">
            {row.state === "done" ? (
              <Check className="h-3 w-3 text-success" />
            ) : row.state === "active" ? (
              <Spinner className="h-3 w-3 text-primary" />
            ) : (
              <Circle className="h-2 w-2 text-muted-foreground-soft" />
            )}
          </span>
          <span className="truncate">{row.label}</span>
        </li>
      ))}
    </ol>
  )
}


function ProvisioningStatusDot({ status, recent }: { status: string; recent?: "completed" | "failed" }) {
  if (status === "running") return <Spinner className="h-3 w-3 text-primary shrink-0" />
  if (status === "failed") return <AlertTriangle className="h-3 w-3 text-destructive shrink-0" />
  if (recent === "completed") return <Check className="h-3 w-3 text-success shrink-0" />
  // needs_provision
  return <span className="h-2 w-2 rounded-full bg-warn shrink-0" />
}

/**
 * Feature-granular step list folded from the `provision.event` feed. Each row
 * is one resolve / build / per-feature install / container step, deduped by the
 * hook so a step never appears twice across its started→completed transition.
 * Richer counterpart to ProvisioningChecklist (the coarse plan view).
 */
function ProvisioningEventSteps({ steps }: { steps: ProvisionStepState[] }) {
  // Active (still installing) first so the eye lands on what's happening now,
  // then most-recently-finished, then the rest.
  const active = steps.filter((s) => s.status === "started")
  const failed = steps.filter((s) => s.status === "failed")
  const done = steps.filter((s) => s.status === "completed").reverse()
  const ordered = [...failed, ...active, ...done]
  return (
    <ol className="ml-1 mt-1 space-y-1 max-h-[180px] overflow-y-auto">
      {ordered.map((s) => (
        <li
          key={s.key}
          className={`flex items-center gap-2 text-[11px] ${
            s.status === "failed"
              ? "text-destructive font-medium"
              : s.status === "started"
                ? "text-foreground font-medium"
                : "text-muted-foreground"
          }`}
        >
          <span className="w-3 h-3 shrink-0 flex items-center justify-center">
            {s.status === "completed" ? (
              <Check className="h-3 w-3 text-success" />
            ) : s.status === "failed" ? (
              <AlertTriangle className="h-3 w-3 text-destructive" />
            ) : (
              <Spinner className="h-3 w-3 text-primary" />
            )}
          </span>
          <span
            className="truncate"
            // The row can be narrower than "label — reason" in the crew canvas
            // banner and chat card (only the toolbar popover is a fixed
            // 420px), and this line-clamps rather than wraps. A native
            // tooltip keeps the reason discoverable even when the ellipsis
            // eats it — the one thing this row exists to not hide.
            title={s.reason ? `${s.label} — ${reasonLabel(s.reason)}` : undefined}
          >
            {s.label}
            {s.reason && (
              <span className="text-muted-foreground-soft" data-testid="provision-step-reason">
                {" "}— {reasonLabel(s.reason)}
              </span>
            )}
          </span>
          {s.durationMs ? (
            <span className="tabular-nums text-muted-foreground-soft shrink-0">{formatProvisionDuration(s.durationMs)}</span>
          ) : null}
        </li>
      ))}
    </ol>
  )
}

// Only display known actions. Event details can also contain commands or logs.
const failureActions = new Map([
  ["post_create", "running the setup command"],
  ["feature_post_create", "running the feature setup command"],
  ["feature_install", "installing a feature"],
  ["resolve_features", "checking the requested features"],
  ["image_build_start", "building the workspace image"],
  ["container_create", "creating the workspace container"],
  ["container_start", "starting the workspace container"],
  ["containerEnv_apply", "setting environment variables"],
  ["storage_preflight", "checking available storage"],
  ["capacity_hold", "reserving resources"],
  ["agent_home", "preparing the agent’s home folder"],
  ["mise", "setting up development tools"],
  ["github_mcp_server", "setting up the GitHub connection"],
  ["verify_binaries", "checking the installed tools"],
  ["toolchain_inventory", "listing the installed tools"],
  ["commit", "saving the workspace image"],
])

function ProvisioningFailure({ crew }: { crew: ProvisioningCrewState }) {
  const tail = crew.buildLogTail ?? crew.recent?.buildLogTail
  const error = crew.error || crew.recent?.error
  const step = crew.failedStep ?? crew.recent?.failedStep
  const failedFeature = (crew.eventSteps ?? crew.recent?.steps)?.find(s => s.status === "failed" && s.feature)
  const action = failedFeature ? "installing a feature" : failureActions.get(step ?? "")
  const details = [error, ...(tail ?? [])].filter(Boolean).join("\n")
  return (
    <div className="ml-4 mt-0.5 min-w-0 text-xs">
      <div className="text-destructive">
        {action ? `Failed while ${action}.` : "The workspace could not be prepared."}
      </div>
      {details && (
        <details className="mt-1">
          <summary className="cursor-pointer text-muted-foreground coarse:min-h-[44px] coarse:leading-12">Details</summary>
          <pre className="mt-1 max-h-48 overflow-auto whitespace-pre-wrap [overflow-wrap:anywhere] font-mono text-[11px]">
            {redactSecrets(details)}
          </pre>
        </details>
      )}
    </div>
  )
}

/** Compact "built 34s ago · N steps (ansible ✓ terraform ✓ …)" line for a
 *  lingering completed build. */
function RecentBuildSummary({ recent }: { recent: NonNullable<ProvisioningCrewState["recent"]> }) {
  const shown = recent.features.slice(0, 4)
  const extra = recent.features.length - shown.length
  return (
    <div className="ml-4 mt-0.5 text-[11px] text-muted-foreground flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
      <span className="text-success">ready</span>
      <span>·</span>
      <span>built {formatProvisionAgo(recent.at)}</span>
      {recent.durationMs ? <><span>·</span><span>{formatProvisionDuration(recent.durationMs)}</span></> : null}
      {recent.stepCount > 0 && <><span>·</span><span>{recent.stepCount} step{recent.stepCount === 1 ? "" : "s"}</span></>}
      {shown.length > 0 && (
        <span className="flex flex-wrap items-center gap-1">
          {shown.map((f) => (
            <span key={f} className="text-foreground">{f} <Check className="inline h-2.5 w-2.5 text-success" /></span>
          ))}
          {extra > 0 && <span>+{extra}</span>}
        </span>
      )}
    </div>
  )
}

/** Expandable BuildKit log tail. Collapsed by default to keep the popover/card
 *  compact; the tail is always one click away so a failure is never opaque. */
function ProvisioningBuildLog({ lines, label = "build log", defaultOpen = false }: {
  lines: string[]
  label?: string
  defaultOpen?: boolean
}) {
  // Track the expanded flag locally, seeded from defaultOpen once. Driving
  // `open` straight off the prop re-applied it on every rerender, so a
  // user-expanded *live* log snapped shut each time new tail lines arrived.
  const [open, setOpen] = useState(defaultOpen)
  return (
    <details
      className="ml-4 mt-1 group"
      open={open}
      onToggle={(e) => setOpen((e.currentTarget as HTMLDetailsElement).open)}
    >
      <summary className="flex items-center gap-1 text-[10px] text-muted-foreground hover:text-foreground cursor-pointer list-none select-none">
        <Terminal className="h-3 w-3" />
        <span>{label}</span>
        <span className="text-muted-foreground-soft">({lines.length})</span>
      </summary>
      <pre className="mt-1 text-[10px] leading-snug font-mono text-muted-foreground bg-muted/40 rounded p-2 max-h-[160px] overflow-auto whitespace-pre-wrap break-words">
        {lines.join("\n")}
      </pre>
    </details>
  )
}

/** "34s ago" / "2m ago" / "1h ago" from an epoch-ms timestamp. */
function formatProvisionAgo(at: number): string {
  const secs = Math.max(0, Math.round((Date.now() - at) / 1000))
  if (secs < 60) return `${secs}s ago`
  const mins = Math.round(secs / 60)
  if (mins < 60) return `${mins}m ago`
  return `${Math.round(mins / 60)}h ago`
}

/** "1.2s" / "340ms" / "2m" for a build/step duration. */
function formatProvisionDuration(ms: number): string {
  if (ms < 1000) return `${ms}ms`
  const secs = ms / 1000
  if (secs < 60) return `${secs.toFixed(secs < 10 ? 1 : 0)}s`
  return `${Math.round(secs / 60)}m`
}

/**
 * Pill that renders a feature reference like
 * "ghcr.io/devcontainers/features/python:1" as just "python" with a
 * brand icon when we recognise the slug. Falls back to the bare slug
 * when we don't have a brand icon for it.
 */

/** What a build actually resolved a feature ref to. */
export interface ResolvedFeatureInfo {
  version?: string
  digest?: string
  /** True when the ref itself names a digest — the only form that cannot drift. */
  pinned: boolean
}

function FeatureChip({
  featureRef,
  resolved,
}: {
  featureRef: string
  resolved?: ResolvedFeatureInfo
}) {
  // Extract the leaf name: ghcr.io/.../features/<name>:<v> → <name>
  const m = featureRef.match(/\/features\/([^:@]+)/)
  const slug = (m?.[1] ?? featureRef).toLowerCase()

  // A floating ref is the quiet hazard: the cache key is the ref as written,
  // so when upstream moves the tag the old image is reused and nothing says
  // so. Say it here, where the operator is already looking at the crew.
  const floating = resolved != null && !resolved.pinned
  const title = resolved
    ? [
        featureRef,
        resolved.version ? `version ${resolved.version}` : null,
        resolved.digest ? resolved.digest : null,
        floating ? "floating ref — a rebuild can change this" : "pinned",
      ]
        .filter(Boolean)
        .join(" · ")
    : featureRef

  return (
    <span
      data-testid="feature-chip"
      title={title}
      className={cn(
        "text-[10px] px-1.5 py-0.5 rounded border",
        floating
          ? "bg-warn/10 text-warn border-warn/30"
          : "bg-muted/60 text-muted-foreground border-border/50",
      )}
    >
      {slug}
      {resolved?.version && (
        <span className="ml-1 opacity-70 tabular-nums">{resolved.version}</span>
      )}
      {/*
        The hazard has to exist as text. The `warn` colour above and the
        `title` attribute both miss a screen-reader user — title is rarely
        announced and never surfaces on keyboard focus, since this is a
        non-interactive span — and colour alone carries no meaning to anyone
        reading without it.
      */}
      {resolved != null && (
        <span className="sr-only">
          {floating
            ? " — floating ref, a rebuild can change this"
            : " — pinned ref"}
        </span>
      )}
    </span>
  )
}

export {
  ProvisioningBadge,
  ProvisioningRow,
  ProvisioningChecklist,
  ProvisioningEventSteps,
  ProvisioningFailure,
  ProvisioningBuildLog,
  RecentBuildSummary,
  ProvisioningStatusDot,
  FeatureChip,
  formatProvisionAgo,
  formatProvisionDuration,
}
