"use client"

import { useEffect, useMemo, useState } from "react"
import { AlertTriangle, Check, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { useAbilities } from "@/hooks/use-abilities"
import { apiFetch } from "@/lib/api-fetch"
import { WorkingMark } from "./messages/working-mark"
import { useWorkspace } from "@/hooks/use-workspace"
import { useProvisioningStatus } from "@/hooks/use-provisioning-status"
import {
  ProvisioningChecklist,
  ProvisioningEventSteps,
  ProvisioningFailure,
  ProvisioningBuildLog,
  RecentBuildSummary,
  formatProvisionAgo,
} from "@/components/layout/app-toolbar-provisioning"

interface CrewProvisioningCardProps {
  crewId?: string
  crewSlug?: string
  /** Fallback message text shown while the live progress feed is still
   *  warming up (the chat event lands before the first provision.* WS
   *  event for the same crew, especially on a cold start). */
  message?: string
  /** Status reported by the chat event itself. When the bridge fails to
   *  enqueue (rate limit, unavailable provisioner) it sets `"failed"` so
   *  this card can render a real error state instead of a spinner that
   *  never resolves — no provision.* event will ever fire for a job that
   *  never started. */
  enqueueStatus?: string
  /** Error string from the bridge when `enqueueStatus === "failed"`. */
  enqueueError?: string
  /** Why the build was refused. "environment_missing": the crew's image is
   *  gone from the server and only an explicit rebuild brings it back. */
  enqueueReason?: string
  /** When the refusal arrived (epoch ms). A build finished before it is old news. */
  refusedAt?: number
  /** The image that was gone. Once the crew selects another, it was rebuilt. */
  missingImage?: string
}

/** Inline build-progress card rendered inside the chat when a user's first
 *  message lands on a crew whose devcontainer image hasn't been built yet.
 *  Subscribes to the same workspace-level provisioning stream the toolbar
 *  popover uses, so updates appear in lockstep across both surfaces.
 */
export function CrewProvisioningCard({
  crewId,
  crewSlug,
  message,
  enqueueStatus,
  enqueueError,
  enqueueReason,
  refusedAt,
  missingImage,
}: CrewProvisioningCardProps) {
  const { workspaceId } = useWorkspace()
  // Track the crew this card is ABOUT, even when the crews list excludes it.
  // The onboarding setup crew is kind='setup' and never appears in that list,
  // so `find()` below returned undefined forever and this card sat on the
  // warm-up spinner for the whole session — while the real build progress sat
  // one unreachable row away.
  const extraCrewIds = useMemo(() => (crewId ? [crewId] : []), [crewId])
  const provisioning = useProvisioningStatus(workspaceId, extraCrewIds)
  const { acknowledge } = provisioning
  const [mountedAt] = useState(() => Date.now())

  const crew = crewId
    ? provisioning.detail.find((d) => d.id === crewId)
    : crewSlug
      ? provisioning.detail.find((d) => d.slug === crewSlug)
      : undefined

  // A refused enqueue created no job. The crew list still says "completed"
  // from the image the database names, so only a build seen after the refusal
  // may replace it. A failed one is remembered too: a later read may say
  // "completed" from that same name, although the image is still gone.
  const refused = enqueueStatus === "failed"
  const status = crew?.status
  const recentOutcome = (crew?.recent?.at ?? 0) > (refusedAt ?? mountedAt) ? crew?.recent?.outcome : undefined
  const [build, setBuild] = useState<"none" | "requested" | "started" | "failed">("none")
  // Another refusal: what was seen of an earlier build says nothing about it.
  const [refusal, setRefusal] = useState(refusedAt)
  if (refusal !== refusedAt) {
    setRefusal(refusedAt)
    setBuild("none")
  }
  useEffect(() => {
    if (status === "running" || recentOutcome === "completed") setBuild("started")
    else if (recentOutcome === "failed") setBuild("failed")
    // Without live events a build can start and fail between two reads.
    else if (status === "failed") setBuild((b) => (b === "started" || b === "requested" ? "failed" : b))
  }, [status, recentOutcome, refusedAt])
  // A crew that already reads "failed" does so from an earlier build.
  const onRequested = () => { if (status !== "failed") setBuild("requested") }
  const buildSeen = status === "running"
    || (status === "failed" ? !!recentOutcome || build === "started" || build === "failed" : recentOutcome === "completed" || (build === "started" && !recentOutcome))
  const rebuilt = !!missingImage && !!crew?.cachedImage && crew.cachedImage !== missingImage
  const showRefusal = refused && !buildSeen && !rebuilt

  // Pre-feed state.
  if (!crew || showRefusal) {
    // Render a hard failure instead of a perpetual spinner. Common causes:
    // rate-limit, Docker provisioner not wired up, the crew's image is gone.
    if (refused && enqueueReason === "environment_missing") {
      return <MissingEnvironment crewId={crewId} crewName={crew?.name ?? crewSlug} workspaceId={workspaceId} onRequested={onRequested} />
    }
    if (refused) {
      return (
        <div className="rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 flex items-start gap-3">
          <AlertTriangle className="h-4 w-4 text-destructive shrink-0 mt-0.5" />
          <div className="flex-1 min-w-0">
            <div className="text-sm font-medium text-foreground mb-0.5">
              {crewSlug ? `Could not start build for ${crewSlug}` : "Could not start build"}
            </div>
            <div className="text-xs text-muted-foreground">
              {message || "Provisioning was not enqueued."}
            </div>
            {enqueueError ? (
              <pre className="text-[11px] text-destructive/90 dark:text-destructive/90 font-mono whitespace-pre-wrap break-words mt-1 max-h-[80px] overflow-hidden">
                {enqueueError.slice(0, 320)}
              </pre>
            ) : null}
          </div>
        </div>
      )
    }

    // Otherwise: warm-up state — a build was kicked off but the WS hasn't
    // replayed the plan yet. The server holds the message and runs it once the
    // workspace is ready (chatbridge AttachPendingMessage), so nothing here asks
    // the person to act.
    return (
      <div className="rounded-lg border border-border bg-muted/20 px-4 py-3 flex items-start gap-3">
        <WorkingMark className="mt-2" />
        <div className="flex-1 min-w-0">
          <div className="text-sm font-medium text-foreground mb-0.5">Preparing the workspace…</div>
          <div className="text-xs text-muted-foreground">
            {message || "Your message is sent as soon as the workspace is ready."}
          </div>
        </div>
      </div>
    )
  }

  // A just-finished build keeps a lingering "ready · built 34s ago" summary so
  // even a sub-minute build is visible after the fact, instead of the card
  // flipping straight back to idle.
  const recentCompleted = crew.status !== "failed" && crew.recent?.outcome === "completed"

  const failed = crew.status === "failed"
  const ready = !failed && (crew.status === "completed" || recentCompleted)

  const tone = failed ? "border-destructive/30 bg-destructive/5" : "border-border bg-muted/20"

  // The message sent while the workspace was built runs by itself once it is
  // ready: the server attached it to the build and replays it, so "ready" is
  // the whole news and never a request to send it again.
  const label = failed
    ? `Build failed for ${crew.name}`
    : recentCompleted && crew.recent
      ? `Workspace ready — built ${formatProvisionAgo(crew.recent.at)}`
      : ready
        ? refused ? "Workspace ready — send your message again" : "Workspace ready — sending your message"
        : "Preparing the workspace…"
  const detailLine = !failed && !ready && crew.activeFeature ? `Installing ${crew.activeFeature}` : undefined

  const dismissable = failed || recentCompleted

  return (
    <div className={`rounded-lg border ${tone} px-4 py-3 flex items-start gap-3`}>
      {failed ? (
        <AlertTriangle className="h-4 w-4 shrink-0 mt-0.5 text-destructive" />
      ) : ready ? (
        <Check className="h-4 w-4 shrink-0 mt-0.5 text-muted-foreground" />
      ) : (
        <WorkingMark className="mt-2" />
      )}
      <div className="flex-1 min-w-0">
        <div className="flex items-start gap-2">
          <div className="text-sm font-medium text-foreground mb-1 flex-1 min-w-0">
            <span>{label}</span>
            {detailLine && <span className="ml-1 font-normal text-muted-foreground">· {detailLine}</span>}
          </div>
          {dismissable && (
            <button
              type="button"
              onClick={() => acknowledge(crew.id)}
              aria-label="Dismiss"
              title="Dismiss"
              className="shrink-0 -mt-0.5 -mr-1 p-0.5 rounded text-muted-foreground hover:text-foreground hover:bg-muted/60 transition-colors"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          )}
        </div>

        {/* ONE coherent step list: prefer the richer provision.event feed, fall
            back to the coarse provision.started plan, then a bare message. */}
        {crew.status === "running" && crew.eventSteps && crew.eventSteps.length > 0 ? (
          <ProvisioningEventSteps steps={crew.eventSteps} />
        ) : crew.status === "running" && crew.steps && crew.steps.length > 0 ? (
          <ProvisioningChecklist
            steps={crew.steps}
            active={crew.step ?? 0}
            message={crew.message}
          />
        ) : crew.status === "running" ? (
          <div className="text-xs text-muted-foreground flex items-center gap-2">
            <span>{crew.message ?? "Pulling base image…"}</span>
            {crew.total ? (
              <span className="tabular-nums shrink-0 text-muted-foreground">
                {crew.step ?? 0}/{crew.total}
              </span>
            ) : null}
          </div>
        ) : null}

        {/* Live build log while running, on demand. */}
        {crew.status === "running" && crew.logTail && crew.logTail.length > 0 && (
          <ProvisioningBuildLog lines={crew.logTail} label="build log" />
        )}

        {crew.status === "failed" && <ProvisioningFailure crew={crew} />}
        {failed && refused && enqueueReason === "environment_missing" && (rebuilt
          // The environment came back before this build: the crew still runs on it.
          ? <div className="text-xs text-muted-foreground">The environment built before is still in use. Send your message again.</div>
          : <RebuildEnvironment key={`${refusedAt}:${crew.recent?.at}`} crewId={crewId} workspaceId={workspaceId} onRequested={onRequested} />
        )}

        {refused && recentCompleted && <div className="text-xs text-muted-foreground">Send your message again.</div>}
        {recentCompleted && crew.recent && <RecentBuildSummary recent={crew.recent} />}
      </div>
    </div>
  )
}

/** The crew's image is gone. */
function MissingEnvironment({ crewId, crewName, workspaceId, onRequested }: { crewId?: string; crewName?: string; workspaceId: string | null; onRequested: () => void }) {
  return (
    <div className="rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 flex items-start gap-3">
      <AlertTriangle className="h-4 w-4 text-destructive shrink-0 mt-0.5" />
      <div className="flex-1 min-w-0">
        <div className="text-sm font-medium text-foreground mb-0.5">
          {crewName ? `The environment of ${crewName} is missing` : "This crew's environment is missing"}
        </div>
        <RebuildEnvironment crewId={crewId} workspaceId={workspaceId} onRequested={onRequested} />
      </div>
    </div>
  )
}

/** How long an accepted rebuild may go unseen. Longer than the 30 s between two
 *  reads of the build status, so a running one has taken this text's place. */
export const REBUILD_UNSEEN_MS = 45_000

/** Whoever may update crews (the role POST /rebuild asks for) rebuilds the
 *  environment here; everyone else reads whom to ask. */
function RebuildEnvironment({ crewId, workspaceId, onRequested }: { crewId?: string; workspaceId: string | null; onRequested: () => void }) {
  const { abilities } = useAbilities()
  const [state, setState] = useState<"idle" | "sending" | "queued" | "unseen">("idle")
  const [error, setError] = useState<string | null>(null)
  useEffect(() => {
    if (state !== "queued") return
    const timer = setTimeout(() => setState("unseen"), REBUILD_UNSEEN_MS)
    return () => clearTimeout(timer)
  }, [state])
  const canRebuild = abilities.can("update", "Crew") && !!crewId && !!workspaceId

  const rebuild = async () => {
    setState("sending")
    setError(null)
    try {
      const res = await apiFetch(`/api/v1/crews/${crewId}/rebuild?workspace_id=${workspaceId}`, { method: "POST" })
      // 409 means a build of this crew already runs.
      if (res.ok || res.status === 409) { setState("queued"); onRequested(); return }
      const body = await res.json().catch(() => null)
      setError(body?.detail || body?.error || `The rebuild could not start (HTTP ${res.status}).`)
    } catch {
      setError("The rebuild could not start. Check your connection and try again.")
    }
    setState("idle")
  }

  return (
    <>
      <div className="text-xs text-muted-foreground" role="status">
        {state === "queued"
          ? "The rebuild has started. Send your message again when it finishes."
          : state === "unseen"
            ? "The rebuild is not running yet, or it has ended. You can start it again."
          : canRebuild
            ? "Your message did not run. Rebuild the environment, then send your message again."
            : "Your message did not run. Ask a workspace owner, admin or manager to rebuild it."}
      </div>
      {error && <div role="alert" className="text-xs text-destructive mt-1">{error}</div>}
      {canRebuild && state !== "queued" && (
        <Button type="button" size="sm" variant="outline" className="mt-2 coarse:min-h-[44px]" disabled={state === "sending"} onClick={() => void rebuild()}>
          Rebuild environment
        </Button>
      )}
    </>
  )
}
