import React from "react"
import { toast } from "@/lib/toast"
import { RefreshCw, AlertTriangle, ChevronRight, ExternalLink, Container, ScrollText, Wrench, Trash2, Loader2, Server, Bot, Terminal, List, Clock, Undo2, Box, Archive } from "lucide-react"
import { StatusDot } from "@/components/ui/status-badge"
import { StatusPill } from "@/components/ui/status-pill"
import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { SettingsCard, SettingsDangerCard, SettingsRow, SettingsSaveBar, SettingsSegmented } from "@/components/features/settings/shared"
import { RuntimeIcon, runtimeBrand } from "@/components/icons/runtime-icons"
import { apiFetch } from "@/lib/api-fetch"
import { withWs } from "@/lib/admin-workspace-query"
import { readApiError } from "@/lib/api-error"
import { cn } from "@/lib/utils"
import type { AgentsStatus, DaemonStatus } from "../types"
import { formatUptime, goDurationSeconds } from "./overview-tab"
import { DiagnosticsCard } from "./diagnostics-card"
import { AdminStrip } from "./admin-kit"

/** One crew hardening control the runtime in use is measured not to deliver. */
export interface RuntimeGap {
  /** The control that is dropped, e.g. "GroupAdd". */
  control: string
  /** What breaks because of it, in an operator's terms. */
  detail: string
}

/** One container runtime present on the host, as GET /api/v1/system/runtime reports it. */
export interface RuntimeEntry {
  runtime: string
  version: string
  socket: string
  /**
   * True for the single runtime this server actually connected to. No entry
   * carries it when the server has no container provider at all — a runtime
   * being installed and a runtime being used are different facts.
   */
  in_use: boolean
  /**
   * Controls this runtime will not honour (#1672). The server sends them on the
   * `in_use` entry only and omits the key entirely when there are none, so this
   * is optional twice over — an older server does not send it at all.
   */
  gaps?: RuntimeGap[]
}

interface RuntimeTabProps {
  runtimeChecking: boolean
  runtimeAvailable: boolean | null
  allRuntimes: RuntimeEntry[]
  runtimeInstallLinks: Record<string, string>
  onCheckRuntime: () => void
  /** Scope for the reads and maintenance actions (the admin API is
   *  workspace-scoped by middleware). */
  workspaceId: string | null
}

// This panel deliberately does NOT poll. Every request behind it re-probes
// every candidate socket — there is no cache — and while that is cheap
// (single-digit milliseconds, concurrent, bounded by the request context) it is
// a cost per open admin tab for information that changes when someone installs
// a runtime, i.e. never on its own. It loads with the tab and refreshes when
// the operator asks. See the note on SystemHandler.inventory.

const RuntimeInventory = React.memo(function RuntimeInventory({
  runtimeChecking,
  runtimeAvailable,
  allRuntimes,
  runtimeInstallLinks,
  onCheckRuntime,
}: Omit<RuntimeTabProps, "workspaceId">) {
  // The runtime in use goes first, wherever the server listed it. The server's
  // order is candidate-probe order, which is not a ranking and is not what an
  // operator opening this panel is looking for.
  const ordered = React.useMemo(
    () => [...allRuntimes].sort((a, b) => Number(b.in_use) - Number(a.in_use)),
    [allRuntimes],
  )
  const anyInUse = ordered.some((rt) => rt.in_use)
  const present = React.useMemo(
    () => new Set(allRuntimes.map((rt) => rt.runtime)),
    [allRuntimes],
  )
  const missing = Object.entries(runtimeInstallLinks).filter(([key]) => !present.has(key))
  // With a runtime present the install links are a footnote, folded into one
  // row; with none they are the only thing to do, so they show.
  const [othersOpen, setOthersOpen] = React.useState(false)
  const showOthers = othersOpen || !runtimeAvailable || ordered.length === 0

  return (
    <SettingsCard icon={Container} tint="var(--purple)"
      title="Container runtime"
      description="This is a report, not a setting."
      footer={runtimeAvailable && ordered.length > 0 ? (
        // The honesty requirement (#1690): `container.provider` accepts only
        // docker, apple or auto — nothing above is a choice the operator can
        // make here (the CLI's mistake, #1689). These two levers are the real ones.
        <span data-testid="runtime-switch-note" title="Crewship drives one runtime at a time. Docker-compatible runtimes share one API and the first socket that answers wins.">
          Use another runtime with <code className="font-mono">DOCKER_HOST</code>; Apple Containers is chosen with <code className="font-mono">container.provider</code> in the server config.
        </span>
      ) : undefined}
    >
      {runtimeChecking && (
        <div className="flex items-center gap-2 border-b border-border px-4 py-3 text-xs text-muted-foreground">
          <RefreshCw className="h-3 w-3 animate-spin" />Detecting runtimes…
        </div>
      )}

      {!runtimeChecking && runtimeAvailable && ordered.length > 0 && (
        <>
          {ordered.map((rt) => {
            const brand = runtimeBrand(rt.runtime)
            return (
              <div key={rt.runtime + rt.socket} className="border-b border-border">
                {/* Row anatomy: the vendor's mark in the 28 px tile, the name
                    with its state, and the socket and version on the right. */}
                <div data-testid={`runtime-row-${rt.runtime}`} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-3">
                  <span data-testid="runtime-icon" className="grid h-7 w-7 shrink-0 place-items-center rounded-lg border border-border bg-surface-subtle">
                    <RuntimeIcon runtime={rt.runtime} className="h-4 w-4" />
                  </span>
                  <div className="flex min-w-0 flex-[1_1_8rem] items-center gap-2 text-control font-medium">
                    <span>{brand.label}</span>
                    <StatusPill status={rt.in_use ? "COMPLETED" : "PENDING"} label={rt.in_use ? "In use" : "Detected"} />
                  </div>
                  <span className="ml-auto min-w-0 truncate font-mono text-label text-muted-foreground">
                    {rt.socket && <span>{rt.socket}</span>}
                    {rt.socket && rt.version && " · "}
                    {rt.version && <span>{rt.version}</span>}
                  </span>
                </div>
                {/*
                  Attached to the row rather than collected into one notice at
                  the foot of the card: a gap is a property of a specific daemon
                  at a specific version. Only the in_use entry ever carries any.
                */}
                {rt.gaps && rt.gaps.length > 0 && (
                  <div data-testid={`runtime-gaps-${rt.runtime}`} className="mx-4 mb-2.5 rounded-lg border border-warn/40 bg-warn/5 px-3 py-2 text-label text-warn">
                    {rt.gaps.map((gap) => (
                      <p key={gap.control} className="flex items-start gap-1.5">
                        <AlertTriangle className="mt-[1px] h-3 w-3 shrink-0" />
                        <span><span className="font-mono font-medium">{gap.control}</span> is not honoured — {gap.detail}</span>
                      </p>
                    ))}
                  </div>
                )}
              </div>
            )
          })}

          {!anyInUse && (
            <p data-testid="runtime-none-in-use" className="mx-4 my-2.5 rounded-lg border border-warn/40 bg-warn/5 px-3 py-2 text-label text-warn">
              No container runtime in use. These are installed, but this server started without a
              container provider (<code>--no-docker</code>, or the provider failed to start). Agents
              cannot run until it has one.
            </p>
          )}

        </>
      )}

      {!runtimeChecking && !runtimeAvailable && (
        <SettingsRow label={<span className="inline-flex items-center gap-1.5"><AlertTriangle className="h-3.5 w-3.5 text-warn" />No runtime detected</span>}
          description="Install a container runtime to run agent containers.">
          <span />
        </SettingsRow>
      )}

      {!runtimeChecking && missing.length > 0 && (
        <>
          {!showOthers && (
            <button type="button" onClick={() => setOthersOpen(true)} aria-expanded={false}
              className="flex w-full items-center gap-1.5 px-4 py-2.5 text-left text-xs text-muted-foreground hover:bg-accent hover:text-foreground">
              <ChevronRight className="size-3.5" />
              {missing.length} other runtime{missing.length === 1 ? "" : "s"} supported
            </button>
          )}
          {showOthers && (
            <div className="grid grid-cols-2 gap-1.5 px-4 py-3 sm:grid-cols-3">
              {missing.map(([key, url]) => (
                <a key={key} data-testid={`runtime-install-${key}`} href={url} target="_blank" rel="noopener noreferrer"
                  className="flex min-w-0 items-center gap-2 rounded-md border border-border px-2.5 py-1.5 text-xs transition-colors hover:bg-accent">
                  <RuntimeIcon runtime={key} className="h-3.5 w-3.5 shrink-0" />
                  <span className="truncate">{runtimeBrand(key).label}</span>
                  <ExternalLink className="ml-auto h-3 w-3 text-muted-foreground" />
                </a>
              ))}
            </div>
          )}
        </>
      )}
      <SettingsRow lead={RefreshCw} label="Re-detect" description="Probe every runtime socket again">
        <Button variant="outline" size="sm" className="h-7 px-2.5 text-xs" onClick={onCheckRuntime} disabled={runtimeChecking}>
          <RefreshCw className={cn("mr-1.5 h-3 w-3", runtimeChecking && "animate-spin")} />
          Re-detect
        </Button>
      </SettingsRow>
    </SettingsCard>
  )
})

// ── The tab ─────────────────────────────────────────────────────────────────

interface LogLevelState {
  level: string
  baseline: string
  expires_at?: string | null
}

/**
 * Admin › Runtime: what runs the agents on this host, and the levers an
 * operator actually has over it.
 *
 *   1. Figures: the runtime in use, the host daemon, agents by state, the
 *      log level.
 *   2. Container runtimes: the inventory (a report, not a setting).
 *   3. Logging: raise or lower verbosity for a while, then back to baseline.
 *   4. Maintenance: find and remove orphaned containers, legacy resources,
 *      and — separated, confirmed — every crew runtime in this workspace.
 *
 * Every figure is what the server reports; nothing here assumes a platform.
 */
export const RuntimeTab = React.memo(function RuntimeTab(props: RuntimeTabProps) {
  const { workspaceId, allRuntimes, runtimeAvailable } = props
  const inUse = allRuntimes.find((rt) => rt.in_use)
  const ws = workspaceId ? encodeURIComponent(workspaceId) : ""
  const daemon = useAdminRead<DaemonStatus>(workspaceId ? `/api/v1/crewshipd?workspace_id=${ws}` : null)
  const agents = useAdminRead<AgentsStatus>(workspaceId ? `/api/v1/agents/crews-status?workspace_id=${ws}` : null)
  // Log level and legacy resources are instance-wide: they load without a
  // workspace. The daemon and crews rows are about one workspace.
  const log = useAdminRead<LogLevelState>(withWs("/api/v1/admin/log-level", workspaceId))
  const daemonUp = goDurationSeconds(daemon.data?.uptime)

  const runtimeLabel = inUse ? `${runtimeBrand(inUse.runtime).label} ${inUse.version ?? ""}`.trim() : null

  return (
    <div className="space-y-4">
      {/* Four figures (Harbor 2 strip): what runs the agents, the host
          daemon, the agents by state, and the log level right now. */}
      <AdminStrip label="Runtime at a glance" items={[
        {
          slot: "runtime", icon: inUse ? <RuntimeIcon runtime={inUse.runtime} /> : <Container />, label: "Runtime",
          value: runtimeAvailable === null ? "Checking…" : inUse ? runtimeLabel : runtimeAvailable ? "Detected · none in use" : "Not detected",
        },
        {
          slot: "daemon", icon: <Server />, label: "Daemon",
          value: daemon.data
            ? `${daemon.data.status === "ok" ? "healthy" : daemon.data.status}${daemonUp !== null ? ` · up ${formatUptime(daemonUp)}` : ""}`
            : !workspaceId ? "In a workspace" : daemon.loading ? "Checking…" : "Not reported",
        },
        {
          slot: "agents", icon: <Bot />, label: "Agents",
          value: agents.data
            ? `${agents.data.running} running · ${agents.data.idle} idle · ${agents.data.queued} queued${agents.data.error ? ` · ${agents.data.error} in error` : ""}`
            : !workspaceId ? "In a workspace" : agents.loading ? "Checking…" : "Not reported",
        },
        {
          slot: "log", icon: <Terminal />, label: "Log level",
          value: log.data ? `${log.data.level}${log.data.expires_at ? ` until ${clock(log.data.expires_at)}` : ""}` : log.loading ? "Checking…" : "Not reported",
        },
      ]} />

      <RuntimeInventory {...props} />
      <DiagnosticsCard />

      <LoggingCard workspaceId={workspaceId} state={log.data} onChange={log.set} />
      <MaintenanceCard workspaceId={workspaceId} />
    </div>
  )
})

/** One read on mount; `set` lets a write replace the answer. */
function useAdminRead<T>(url: string | null) {
  const [data, setData] = React.useState<T | null>(null)
  const [loading, setLoading] = React.useState(!!url)
  React.useEffect(() => {
    if (!url) return
    let cancelled = false
    ;(async () => {
      try {
        const res = await apiFetch(url)
        const body = res?.ok ? ((await res.json()) as T) : null
        if (!cancelled) setData(body)
      } catch {
        if (!cancelled) setData(null)
      } finally {
        if (!cancelled) setLoading(false)
      }
    })()
    return () => { cancelled = true }
  }, [url])
  return { data, loading, set: setData }
}

const clock = (iso: string) => new Date(iso).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })

const LEVELS = ["debug", "info", "warn", "error"] as const
const DURATIONS = [
  { label: "15 min", seconds: 900 },
  { label: "1 hour", seconds: 3600 },
  { label: "4 hours", seconds: 14400 },
] as const

const DEFAULT_TTL = 900

/** One row of the instance audit, as GET /admin/instance/audit lists it. */
interface LevelChange {
  id: string
  user_email?: string | null
  action: string
  metadata: string
  created_at: string
}

/** "debug → error for 1 hour", or "back to debug, time ran out". */
function describeChange(c: LevelChange): string {
  let m: { from?: string; to?: string; ttl_seconds?: number } = {}
  try { m = JSON.parse(c.metadata) } catch { /* shown without detail */ }
  if (c.action === "instance.log_level_reverted") return `${m.from ?? "?"} → ${m.to ?? "?"} · time ran out`
  const ttl = m.ttl_seconds ? DURATIONS.find((d) => d.seconds === m.ttl_seconds)?.label ?? `${Math.round(m.ttl_seconds / 60)} min` : null
  return `${m.from ?? "?"} → ${m.to ?? "?"}${ttl ? ` for ${ttl}` : ""}`
}

function LoggingCard({ workspaceId, state, onChange }: { workspaceId: string | null; state: LogLevelState | null; onChange: (s: LogLevelState) => void }) {
  // The picked level is a draft until the page's Save bar applies it; null
  // follows whatever the server reports.
  const [draftLevel, setDraftLevel] = React.useState<string | null>(null)
  const [ttl, setTtl] = React.useState<number>(DEFAULT_TTL)
  const [busy, setBusy] = React.useState(false)
  // Who changed the level and when: the instance audit, re-read after each
  // change. An instance admin reads it; for anyone else it stays hidden.
  const [rev, setRev] = React.useState(0)
  const history = useAdminRead<LevelChange[]>(`/api/v1/admin/instance/audit?entity_id=log-level&limit=3&rev=${rev}`)
  const level = draftLevel ?? state?.level ?? "debug"
  /** PUT the level; throws the server's reason so the caller decides how to show it. */
  const put = async (body: { level: string; ttl_seconds: number }) => {
    setBusy(true)
    try {
      const res = await apiFetch(withWs("/api/v1/admin/log-level", workspaceId), {
        method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
      })
      if (!res.ok) throw new Error(await readApiError(res, "The log level was not changed"))
      onChange(await res.json())
      setRev((n) => n + 1)
    } catch (e) {
      throw e instanceof Error ? e : new Error("The log level was not changed")
    } finally {
      setBusy(false)
    }
  }
  const overridden = !!state && (state.level !== state.baseline || !!state.expires_at)
  const changed = draftLevel !== null && (!state || draftLevel !== state.level)
  // Dropping back only means something away from the baseline.
  const atBaseline = !!state && level === state.baseline
  const apply = async () => {
    await put({ level, ttl_seconds: ttl })
    setDraftLevel(null)
    setTtl(DEFAULT_TTL)
  }
  return (
    <SettingsCard icon={ScrollText} tint="var(--info)" title="Logging"
      description="Raise verbosity for a while; it drops back to the baseline by itself."
      footer={history.data && history.data.length > 0 ? (
        <div className="min-w-0">
          <span>Recent changes</span>
          <ul className="mt-0.5 grid gap-0.5" data-slot="log-history">
            {history.data.map((c) => (
              <li key={c.id}>
                <span className="tabular-nums">{clock(c.created_at)}</span>
                {" · "}<span className="text-foreground">{describeChange(c)}</span>
                {" · "}{c.action === "instance.log_level_reverted" ? "the server" : c.user_email ?? "someone"}
              </li>
            ))}
          </ul>
        </div>
      ) : undefined}>
      <SettingsRow lead={List} label="Level"
        description={state ? (
          <span data-slot="log-current" className="inline-flex flex-wrap items-center gap-1.5">
            <StatusDot status={overridden ? "BLOCKED" : "COMPLETED"} />
            {overridden
              ? `Now ${state.level}${state.expires_at ? ` until ${clock(state.expires_at)}` : ""} · baseline ${state.baseline}`
              : `Baseline from CREWSHIP_LOG_LEVEL: ${state.baseline}`}
            {overridden && <span className="text-muted-foreground-soft">· set on the server (CREWSHIP_LOG_LEVEL)</span>}
          </span>
        ) : "Not reported"}>
        <SettingsSegmented label="Level" options={LEVELS.map((l) => ({ value: l, label: l }))} value={level} onChange={setDraftLevel} disabled={busy} />
      </SettingsRow>
      <SettingsRow lead={Clock} label="Drop back after"
        description={atBaseline ? "Only for a level other than the baseline" : "A raised level returns to the baseline by itself"}>
        <SettingsSegmented label="Duration" options={DURATIONS.map((d) => ({ value: d.seconds, label: d.label }))} value={ttl} onChange={setTtl} disabled={busy || atBaseline} />
      </SettingsRow>
      {state && overridden && (
        <SettingsRow lead={Undo2} label={`Back to ${state.baseline}`} description="Now, without waiting for the timer">
          {/* An action, not an edit: it commits on the spot. */}
          <Button variant="outline" size="sm" className="h-7 px-2.5 text-xs" disabled={busy}
            onClick={() => put({ level: state.baseline, ttl_seconds: 0 })
              .then(() => { setDraftLevel(null); toast.success(`Back to ${state.baseline}`) })
              .catch((e: Error) => toast.error(e.message))}>
            {busy && <Loader2 className="mr-1.5 h-3 w-3 animate-spin" />}Back to {state.baseline}
          </Button>
        </SettingsRow>
      )}
      {/* The edit joins the page's Save bar. A level change is the edit; a
          duration only means something with one. */}
      <SettingsSaveBar label="Logging" count={changed ? (ttl !== DEFAULT_TTL ? 2 : 1) : 0} saving={busy}
        onSave={apply} onDiscard={() => { setDraftLevel(null); setTtl(DEFAULT_TTL) }} />
    </SettingsCard>
  )
}

interface OrphanReport {
  orphans: { crew_id: string; slug: string; container_id: string; reaped: boolean }[]
  count: number
  applied: boolean
  inspected: number
  identified: number
  detector_inert: boolean
}

const PROVIDER_ONLY = "Only available with the Docker provider."

function MaintenanceCard({ workspaceId }: { workspaceId: string | null }) {
  const ws = workspaceId ? encodeURIComponent(workspaceId) : ""
  const [busy, setBusy] = React.useState<"check" | "reap" | "legacy" | "prune" | null>(null)
  const [orphans, setOrphans] = React.useState<OrphanReport | null>(null)
  const [legacy, setLegacy] = React.useState<boolean | null>(null)
  const [result, setResult] = React.useState<string | null>(null)
  // The two confirmations (POP-02): removing the orphans found, and the
  // Danger zone's every-runtime removal behind the typed word.
  const [reapOpen, setReapOpen] = React.useState(false)
  const [pruneOpen, setPruneOpen] = React.useState(false)

  React.useEffect(() => {
    let cancelled = false
    ;(async () => {
      try {
        const res = await apiFetch(withWs("/api/v1/admin/legacy-resources", workspaceId))
        const body = res?.ok ? await res.json() : null
        if (!cancelled) setLegacy(body ? !!body.present : false)
      } catch {
        if (!cancelled) setLegacy(false)
      }
    })()
    return () => { cancelled = true }
  }, [ws])

  /** POST an admin action; returns the body or null after saying why. */
  const post = async <T,>(path: string, fallback: string): Promise<T | null> => {
    try {
      const res = await apiFetch(withWs(path, workspaceId), { method: "POST" })
      if (res.status === 503) { toast.error(PROVIDER_ONLY); setResult(PROVIDER_ONLY); return null }
      if (!res.ok) { const m = await readApiError(res, fallback); toast.error(m); setResult(m); return null }
      return (await res.json()) as T
    } catch {
      toast.error(fallback)
      setResult(fallback)
      return null
    }
  }

  const check = async () => {
    setBusy("check")
    const r = await post<OrphanReport>("/api/v1/admin/reap-orphan-containers", "The check did not run")
    if (r) {
      setOrphans(r)
      setResult(r.detector_inert
        ? `Inspected ${r.inspected} containers, but none reports its token fingerprint — the check cannot tell orphans apart yet.`
        : r.count === 0 ? `No orphaned containers among ${r.inspected} inspected.` : `${r.count} orphaned container${r.count === 1 ? "" : "s"} found.`)
    }
    setBusy(null)
  }
  /** Throws when refused, so the confirmation stays open. */
  const reap = async () => {
    setBusy("reap")
    const r = await post<OrphanReport>("/api/v1/admin/reap-orphan-containers?apply=true", "The containers were not removed")
    setBusy(null)
    if (!r) throw new Error("The containers were not removed")
    const n = r.orphans.filter((o) => o.reaped).length
    setOrphans(r)
    setResult(`Removed ${n} of ${r.count} orphaned container${r.count === 1 ? "" : "s"}.`)
    toast.success(`Removed ${n} container${n === 1 ? "" : "s"}`)
  }
  const pruneLegacy = async () => {
    setBusy("legacy")
    const r = await post<{ removed: string[]; count: number }>("/api/v1/admin/prune-legacy-resources", "Legacy resources were not removed")
    if (r) {
      setLegacy(false)
      setResult(`Removed ${r.count} legacy resource${r.count === 1 ? "" : "s"}.`)
      toast.success("Legacy resources removed")
    }
    setBusy(null)
  }
  /** Throws when refused, so the confirmation stays open with the word typed. */
  const pruneCrews = async () => {
    setBusy("prune")
    const r = await post<{ removed: string[]; count: number }>("/api/v1/admin/prune-crew-runtimes", "Crew runtimes were not removed")
    setBusy(null)
    if (!r) throw new Error("Crew runtimes were not removed")
    setResult(`Removed the runtime of ${r.count} crew${r.count === 1 ? "" : "s"}. Images were kept.`)
    toast.success("Crew runtimes removed")
  }
  const noWs = workspaceId ? undefined : "Choose a workspace: this acts on one workspace's crews"
  const found = orphans && !orphans.applied ? orphans.count : 0

  return (
    <>
    <SettingsCard icon={Wrench} tint="var(--warn)" title="Maintenance" description="Checking changes nothing. Each clean-up says what it removes first.">
      <SettingsRow lead={Box} label="Orphaned containers"
        description="Still holding a token from before the master key was rotated">
        <span className="flex flex-wrap items-center justify-end gap-1.5">
          <Button variant="outline" size="sm" className="h-7 px-2.5 text-xs" disabled={busy !== null || !workspaceId} title={noWs} onClick={check}>
            {busy === "check" && <Loader2 className="mr-1.5 h-3 w-3 animate-spin" />}Check
          </Button>
          {found > 0 && (
            <Button variant="ghost" size="sm" className="h-7 px-2.5 text-xs text-destructive" disabled={busy !== null || !workspaceId} title={noWs} onClick={() => setReapOpen(true)}>
              Remove {found}
            </Button>
          )}
        </span>
      </SettingsRow>
      {orphans && orphans.orphans.length > 0 && (
        <ul className="border-b border-border px-4 pb-2.5 text-label text-muted-foreground" data-slot="orphan-list">
          {orphans.orphans.map((o) => (
            <li key={o.container_id} className="flex items-center gap-2 font-mono">
              <StatusDot status={o.reaped ? "COMPLETED" : "BLOCKED"} />{o.slug} · {o.container_id.slice(0, 12)}
            </li>
          ))}
        </ul>
      )}
      {legacy && (
        <SettingsRow lead={Archive} label="Legacy resources" description="Containers and volumes from an older naming scheme; nothing uses them">
          <Button variant="outline" size="sm" className="h-7 px-2.5 text-xs" disabled={busy !== null} onClick={pruneLegacy} data-testid="legacy-remove">
            {busy === "legacy" && <Loader2 className="mr-1.5 h-3 w-3 animate-spin" />}Remove
          </Button>
        </SettingsRow>
      )}
      {result && <p className="px-4 py-2.5 text-label text-muted-foreground motion-safe:animate-in motion-safe:fade-in-0" role="status" data-slot="maintenance-result">{result}</p>}
    </SettingsCard>

    {/* The endpoint acts on this workspace's crews (authedAdminWrite), so the
        card says so rather than promising the whole instance. */}
    <SettingsDangerCard icon={AlertTriangle} title="Danger zone" description="Irreversible actions on this workspace's crews">
      <SettingsRow label="Remove every crew runtime"
        description="Type “remove” to confirm. Crews rebuild their containers on the next run.">
        <Button variant="destructive" size="sm" className="h-7 px-2.5 text-xs" disabled={busy !== null || !workspaceId} title={noWs} onClick={() => setPruneOpen(true)}>
          <Trash2 className="mr-1.5 h-3 w-3" />Remove every runtime…
        </Button>
      </SettingsRow>
    </SettingsDangerCard>

    <ConfirmDialog open={reapOpen} onOpenChange={setReapOpen} destructive
      title={`Remove ${found} orphaned container${found === 1 ? "" : "s"}?`}
      description="Containers left behind with a token from before the master key was rotated."
      consequences={[
        { tone: "lost", text: `${found} container${found === 1 ? "" : "s"} stopped and deleted` },
        { tone: "kept", text: "Volumes and images stay" },
      ]}
      confirmLabel={`Remove ${found}`}
      onConfirm={reap} />
    <ConfirmDialog open={pruneOpen} onOpenChange={setPruneOpen} destructive
      title="Remove every crew runtime?"
      description="Stops and deletes the containers and volumes of every crew in this workspace."
      consequences={[
        { tone: "lost", text: "Every crew's containers and volumes in this workspace" },
        { tone: "kept", text: "Images stay cached, so crews rebuild fast on their next run" },
        { tone: "kept", text: "Crews, agents and their settings" },
      ]}
      typeToConfirm="remove"
      confirmLabel="Remove every runtime"
      onConfirm={pruneCrews} />
    </>
  )
}
