import Link from "next/link"
import React, { type CSSProperties } from "react"
import { motion, useReducedMotion } from "motion/react"
import {
  Activity, AlertTriangle, Archive, BadgeCheck, Boxes, Bot, CalendarDays, Check, ChevronRight, CircleDollarSign, Container, Cpu, Database,
  HardDrive, Info, KeyRound, Loader2, Play, Plug, Radio, ScrollText, ShieldCheck, Sparkles, Users,
  type LucideIcon,
} from "lucide-react"

import { cn } from "@/lib/utils"
import { StatusPill } from "@/components/ui/status-pill"
import { StatusDot } from "@/components/ui/status-badge"
import { Skeleton } from "@/components/ui/skeleton"
import { AppearStack } from "@/components/ui/detail"
import { CrewshipLogo } from "@/components/branding/crewship-logo"
import { SettingsCard } from "@/components/features/settings/shared"
import { runtimeBrand } from "@/components/icons/runtime-icons"
import type {
  Stats, AdminHealth, LicenseInfo, TelemetryInfo, VersionInfo, SecurityPosture, JournalIntegrity,
  KeeperStatus, DaemonStatus, AuxStatus, AgentsStatus, KeeperHealth, TimeseriesPoint,
} from "../types"

/**
 * Admin › Overview — the instance at a glance, most urgent first.
 *
 *   1. Identity + verdict: which build, which edition, up how long, and one
 *      line of checks (database, engine, runtime, host daemon, disk, journal).
 *   2. Capacity against the licence, as bars.
 *   3. What needs attention (posture findings, each with its fix) beside the
 *      week's runs.
 *   4. Platform, integrity, AI helpers and the licence, as Settings-style cards.
 *
 * Every figure is one the server measures itself, so the page reads the same
 * on Linux, macOS and Windows, on a laptop or a cloud VM; the one host-level
 * figure, disk capacity, says "unavailable" where the server cannot read it.
 * Each prop may still be loading (null) — a card shows a skeleton line, never
 * a made-up zero.
 */
interface OverviewTabProps {
  stats: Stats | null
  runtimeAvailable: boolean | null
  runtimeInfo: { runtime: string; version: string; socket: string } | null
  health: AdminHealth | null
  license: LicenseInfo | null
  telemetry: TelemetryInfo | null
  version: VersionInfo | null
  posture: SecurityPosture | null
  journal: JournalIntegrity | null
  keeper: KeeperStatus | null
  daemon?: DaemonStatus | null
  aux?: AuxStatus | null
  agents?: AgentsStatus | null
  keeperHealth?: KeeperHealth | null
  runs?: TimeseriesPoint[] | null
  cost?: TimeseriesPoint[] | null
  /** True while the journal chain is still being walked. */
  journalPending?: boolean
  /** An instance admin in no workspace: the runs and the host daemon are read
   *  per workspace, so they say so instead of loading forever. */
  noWorkspace?: boolean
}

// ── formatting ───────────────────────────────────────────────────────────

export function formatUptime(sec: number): string {
  if (sec < 60) return `${Math.max(0, Math.floor(sec))}s`
  const d = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  return `${m}m`
}

/** Go duration ("5m53.3s", "2h1m0s") → seconds, for the daemon's uptime. */
export function goDurationSeconds(s: string | undefined): number | null {
  if (!s) return null
  let total = 0
  let matched = false
  for (const [, n, unit] of s.matchAll(/([\d.]+)(h|ms|m|s|µs|us|ns)/g)) {
    matched = true
    const v = Number(n)
    total += unit === "h" ? v * 3600 : unit === "m" ? v * 60 : unit === "s" ? v : 0
  }
  return matched ? total : null
}

function formatBytes(b: number): string {
  if (b < 1000) return `${b} B`
  const units = ["kB", "MB", "GB", "TB", "PB"]
  let v = b / 1000
  let i = 0
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000
    i++
  }
  return `${v.toFixed(1)} ${units[i]}`
}

/** "3 / 15" where a ceiling applies, the bare count where none does. */
function against(used: number, limit?: number): string {
  if (!limit || limit <= 0) return `${used}`
  return `${used} / ${limit}`
}

/** True when a licensed ceiling is exceeded — the row turns red and says what
 *  that means, instead of printing "101 / 15" in the same grey as "1 / 5". */
export function overLimit(used: number, limit?: number): boolean {
  return Boolean(limit && limit > 0 && used > limit)
}

const EDITION_LABEL: Record<string, string> = { community: "Community Edition", team: "Team Edition", enterprise: "Enterprise Edition" }
export const editionLabel = (edition?: string) =>
  edition ? EDITION_LABEL[edition] ?? `${edition.charAt(0).toUpperCase()}${edition.slice(1)} Edition` : "Edition unknown"

/**
 * What a person can DO about a posture finding, by key. A finding without a
 * verb is a worry; with one it is a task. Keys mirror
 * internal/api/admin_security_posture.go; an unknown key gets no action, not
 * a made-up one.
 */
export const FINDING_ACTIONS: Record<string, { label: string; href: string }> = {
  no_backup_recorded: { label: "Create a backup", href: "/admin/backups" },
  rate_limit_disabled: { label: "Limits", href: "/admin?tab=ratelimits" },
  signup_open: { label: "People", href: "/admin/people" },
  seed_account_default_password: { label: "People", href: "/admin/people" },
  seed_account_default_password_suspended: { label: "People", href: "/admin/people" },
  privileged_credentials_enabled: { label: "Access & Secrets", href: "/settings?tab=access" },
  private_endpoints_in_use: { label: "Security", href: "/admin/security" },
  private_endpoints_ceiling_open: { label: "Security", href: "/admin/security" },
  encryption_key_generated: { label: "Key custody", href: "/admin/backups?section=keys" },
  encryption_key_missing: { label: "Key custody", href: "/admin/backups?section=keys" },
  plaintext_secrets_allowed: { label: "Access & Secrets", href: "/settings?tab=access" },
}

const SEVERITY_ORDER: Record<string, number> = { high: 0, medium: 1, low: 2, info: 3 }

/**
 * What "generated" costs you, in one line. An auto-bootstrapped key is written
 * to <dataDir>/secrets.env, next to the database it protects — so a copied
 * disk, a restored snapshot or a stray backup carries the ciphertext AND what
 * opens it.
 */
function keySourceLabel(src?: string): string {
  switch (src) {
    case "generated":
      return "Generated"
    case "external":
      return "External"
    case undefined:
    case "":
      return "Unknown"
    default:
      return src
  }
}

function keySourceNote(src?: string): string | undefined {
  if (src === "generated") return "The key file sits beside the database, so a disk copy carries both"
  if (src === "external") return "Injected by the environment"
  return undefined
}

type Check = { key: string; icon: LucideIcon; label: string; detail: string; state: "ok" | "warn" | "bad" | "pending" | "na" }

const STATE_DOT: Record<Check["state"], string> = {
  ok: "COMPLETED", warn: "BLOCKED", bad: "FAILED", pending: "PENDING", na: "UNKNOWN",
}

// ── the tab ──────────────────────────────────────────────────────────────

export const OverviewTab = React.memo(function OverviewTab({
  stats, runtimeAvailable, runtimeInfo, health, license, telemetry,
  version, posture, journal, keeper, daemon = null, aux = null, agents = null,
  keeperHealth = null, runs = null, cost = null, journalPending = false, noWorkspace = false,
}: OverviewTabProps) {
  // runtimeInfo is the runtime actually IN USE, and it is null when runtimes
  // are installed but the server holds no container provider (--no-docker, or
  // one that failed to start) — a different state from "not detected" (#1690).
  const runtimeLabel =
    runtimeAvailable === null
      ? "Checking…"
      : !runtimeAvailable
        ? "Not detected"
        : runtimeInfo
          ? `${runtimeBrand(runtimeInfo.runtime).label} ${runtimeInfo.version ?? ""}`.trim()
          : "Detected · none in use"

  const warnings = [...(posture?.warnings ?? [])].sort(
    (a, b) => (SEVERITY_ORDER[a.severity] ?? 9) - (SEVERITY_ORDER[b.severity] ?? 9),
  )
  const journalEntries = journal?.count ?? journal?.entries_verified ?? journal?.entries
  const journalOK = journal?.ok ?? journal?.valid
  const diskPct = health?.disk && !health.disk.error ? Math.round(health.disk.used_pct ?? 0) : null
  const daemonUp = goDurationSeconds(daemon?.uptime)
  const noBackup = warnings.some((w) => w.key === "no_backup_recorded")

  // Real probes, never a hardcoded green (#868).
  const checks: Check[] = [
    {
      key: "db", icon: Database, label: "Database",
      detail: health === null ? "Checking…" : health.db?.connected ? "Connected" : "Unreachable",
      state: health === null ? "pending" : health.db?.connected ? "ok" : "bad",
    },
    {
      key: "engine", icon: Cpu, label: "Engine",
      detail: health ? `Up ${formatUptime(health.uptime_seconds)}` : "Checking…",
      state: health ? "ok" : "pending",
    },
    {
      key: "runtime", icon: Container, label: "Containers", detail: runtimeLabel,
      state: runtimeAvailable === null ? "pending" : runtimeAvailable && runtimeInfo ? "ok" : runtimeAvailable ? "warn" : "bad",
    },
    {
      key: "daemon", icon: Plug, label: "Host daemon",
      detail: daemon ? `${daemon.connections} connection${daemon.connections === 1 ? "" : "s"}` : noWorkspace ? "In a workspace" : "Checking…",
      state: daemon === null ? (noWorkspace ? "na" : "pending") : daemon.status === "ok" ? "ok" : "bad",
    },
    {
      key: "disk", icon: HardDrive, label: "Disk",
      detail: health === null ? "Checking…" : diskPct === null ? "Unavailable" : `${diskPct}% used`,
      state: health === null ? "pending" : diskPct === null ? "warn" : diskPct >= 90 ? "bad" : diskPct >= 75 ? "warn" : "ok",
    },
    {
      key: "journal", icon: ScrollText, label: "Journal",
      detail: journalPending ? "Verifying…" : journal === null ? "Not checked" : journalOK === false || journal.error ? "Broken chain" : "Chain intact",
      state: journalPending ? "pending" : journal === null ? "warn" : journalOK === false || journal.error ? "bad" : "ok",
    },
  ]
  const bad = checks.filter((c) => c.state === "bad").length
  const findings = warnings.filter((w) => w.severity === "high" || w.severity === "medium").length

  const runTotal = runs ? runs.reduce((a, p) => a + p.value, 0) : null
  const busiest = runs && runs.length ? runs.reduce((a, p) => (p.value > a.value ? p : a), runs[0]) : null

  return (
    <div className="space-y-4">
      <AppearStack>
        {/* ── Identity + verdict (Harbor 2 status): the logo, the build, and
            the one-line verdict on the right. */}
        <section aria-label="Instance status" className="flex flex-wrap items-center gap-3" data-slot="admin-hero">
          <span className="icon-tile grid h-12 w-12 shrink-0 place-items-center rounded-xl" style={{ "--ic": "var(--mark)" } as CSSProperties} aria-hidden>
            <CrewshipLogo tight className="h-6 w-auto" />
          </span>
          <div className="min-w-0 flex-[1_1_16rem]">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-title font-semibold leading-tight tracking-tight">
                Crewship {version ? <span className="font-mono">{version.current}</span> : null}
              </h2>
              {license ? (
                <StatusPill tone="blue" label={editionLabel(license.edition)} />
              ) : (
                <Skeleton className="h-5 w-32 rounded-full" />
              )}
              {version?.newer && version.latest && (
                <a href={version.url ?? undefined} target="_blank" rel="noopener noreferrer" className="rounded-full focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50">
                  <StatusPill tone="blue" label={`${version.latest} available`} />
                </a>
              )}
            </div>
            <div className="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-label text-muted-foreground [&>span]:whitespace-nowrap">
              {version ? (
                <>
                  {version.commit && <span title={version.commit}>{version.commit.slice(0, 9)}{version.dirty ? "+dirty" : ""}</span>}
                  {version.build_time && <span>· built {new Date(version.build_time).toLocaleDateString(undefined, { day: "numeric", month: "short", year: "numeric" })}</span>}
                  {version.os && <span>· {version.os}/{version.arch}</span>}
                  {version.go_version && <span className="hidden sm:inline">· {version.go_version}</span>}
                </>
              ) : (
                <Skeleton className="h-3.5 w-64" />
              )}
            </div>
          </div>
          <div className="flex items-center gap-2 sm:flex-col sm:items-end sm:gap-1">
            {health === null || posture === null ? (
              <Skeleton className="h-6 w-36 rounded-full" />
            ) : bad > 0 ? (
              <StatusPill tone="danger" label={`${bad} check${bad === 1 ? "" : "s"} failing`} />
            ) : findings > 0 ? (
              <StatusPill tone="warn" label={`${findings} finding${findings === 1 ? "" : "s"} to review`} />
            ) : (
              <StatusPill tone="success" label="All systems healthy" />
            )}
            <span className="font-mono text-micro text-muted-foreground">{health ? `up ${formatUptime(health.uptime_seconds)}` : ""}</span>
          </div>
        </section>

        {/* ── Six checks, each its own tile: icon, name, a dot and one line. */}
        <ul className="grid grid-cols-2 gap-2 lg:grid-cols-3 2xl:grid-cols-6" aria-label="Health checks">
          {checks.map((c) => (
            <li key={c.key} data-check={c.key} data-state={c.state}
              className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-2.5 gap-y-0.5 rounded-card border border-border bg-card px-3 py-2.5">
              <span className="row-span-2 grid size-[var(--control-md)] place-items-center rounded-lg bg-surface-subtle text-muted-foreground" aria-hidden>
                <c.icon className="h-4 w-4" />
              </span>
              <b className="truncate text-control font-semibold">{c.label}</b>
              {c.state === "pending" ? <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" aria-hidden /> : <StatusDot status={STATE_DOT[c.state]} />}
              <span className={cn("col-span-2 truncate text-label", c.state === "bad" ? "text-destructive" : c.state === "warn" ? "text-warn" : "text-muted-foreground")}>
                {c.detail}
              </span>
            </li>
          ))}
        </ul>

        {/* ── Capacity against the licence: four figures in one strip. */}
        <section aria-label="Capacity" className="grid grid-cols-2 overflow-hidden rounded-card border border-border bg-card lg:grid-cols-4">
          <Kpi icon={Boxes} label="Crews" used={stats?.crews} limit={license?.max_crews} testId="admin-capacity-crews"
            note={overLimit(stats?.crews ?? 0, license?.max_crews) ? "Over the licensed limit — new crews are refused" : undefined} />
          <Kpi icon={Users} label="Members" used={stats?.users} limit={license?.max_members}
            note={overLimit(stats?.users ?? 0, license?.max_members) ? "Over the licensed seats — invitations are refused" : undefined} />
          <Kpi icon={Bot} label="Agents" used={stats?.agents}
            note={agents ? `${agents.running} running · ${agents.queued} queued${agents.error ? ` · ${agents.error} in error` : ""}` : license?.max_agents_per_crew ? `≤ ${license.max_agents_per_crew} per crew` : undefined}
            tone={agents?.error ? "bad" : undefined} />
          <Kpi icon={Activity} label="Running now" used={stats?.running} tone={stats && stats.running > 0 ? "live" : undefined} />
        </section>

        {/* ── The cards, three to a row on a wide screen. */}
        <div className="grid items-start gap-4 md:grid-cols-2 xl:grid-cols-3" data-slot="admin-dash-grid">
          {/* Needs attention: first and present even when empty — an absent
              block reads as "not checked", an explicit all-clear is a
              different claim. It appears when the posture was READ, not when
              it was bad. Findings are one line each and open for the rest. */}
          <div className="min-w-0 md:col-span-2">
            {posture ? (
              <SettingsCard icon={AlertTriangle} tint={warnings.length ? "var(--warn)" : "var(--success)"}
                title="Needs attention">
                {warnings.length === 0 ? (
                  <div className="flex items-center gap-2 px-4 py-4 text-label text-muted-foreground">
                    <Check className="size-3.5 text-success" />
                    Nothing needs attention — no posture warnings on this instance.
                  </div>
                ) : (
                  <div className="max-h-72 overflow-y-auto" data-slot="admin-findings">
                    {warnings.map((wn) => <Finding key={wn.key} finding={wn} />)}
                  </div>
                )}
              </SettingsCard>
            ) : (
              <Skeleton className="min-h-40 w-full rounded-card" />
            )}
          </div>

          {/* ── The week's runs, as figures. */}
          <SettingsCard icon={Activity} tint="var(--success)" title="Runs this week">
            {runs === null && noWorkspace ? (
              <p className="px-4 py-4 text-label text-muted-foreground">Runs are counted per workspace — open one to see its week.</p>
            ) : runs === null ? (
              <div className="space-y-2 p-4"><Skeleton className="h-4 w-full" /><Skeleton className="h-4 w-3/5" /></div>
            ) : (
              <div data-slot="admin-runs">
                <Row icon={Play} label="Runs" description="runs in the last 7 days">
                  <span className="tabular-nums text-foreground">{(runTotal ?? 0).toLocaleString()}</span>
                </Row>
                {busiest && busiest.value > 0 && (
                  <Row icon={CalendarDays} label="Busiest day">
                    <span className="tabular-nums">{WEEKDAY[new Date(busiest.ts).getUTCDay()]} · {busiest.value}</span>
                  </Row>
                )}
                {cost && (
                  <Row icon={CircleDollarSign} label="Cost (7 d)">
                    <span className="tabular-nums text-foreground">{formatUsd(cost.reduce((a, p) => a + p.value, 0))}</span>
                  </Row>
                )}
              </div>
            )}
          </SettingsCard>

          {/* ── Platform: what is running, and what it is running on. */}
          <SettingsCard icon={Cpu} tint="var(--purple)" title="Platform" compactHeader>
            <Row icon={Cpu} label="Engine" description={health?.log_level?.level ? `Log level ${health.log_level.level}${health.log_level.expires_at ? " (temporary)" : ""}` : undefined}>
              {health ? <><StatusDot status="COMPLETED" className="mr-1.5" />Up {formatUptime(health.uptime_seconds)}</> : "Checking…"}
            </Row>
            <Row icon={Database} label="Database" description="SQLite">
              <StatusDot status={checks[0].state === "ok" ? "COMPLETED" : checks[0].state === "bad" ? "FAILED" : "PENDING"} className="mr-1.5" />
              {checks[0].state === "bad" && health?.db?.error ? `Unreachable (${health.db.error})` : checks[0].detail}
            </Row>
            <Row icon={Container} label="Container runtime" description={runtimeInfo?.socket}>
              <StatusDot status={runtimeAvailable === true ? "COMPLETED" : "BLOCKED"} className="mr-1.5" />{runtimeLabel}
            </Row>
            <Row icon={Plug} label="Host daemon" description="How agents reach the host">
              {daemon ? <><StatusDot status={daemon.status === "ok" ? "COMPLETED" : "FAILED"} className="mr-1.5" />{daemon.connections} conn.{daemonUp !== null ? ` · up ${formatUptime(daemonUp)}` : ""}</> : noWorkspace ? "Read in a workspace" : "Checking…"}
            </Row>
            <Row icon={HardDrive} label="Disk" description={health?.disk?.path}>
              {/* The data volume is the one that fills in practice. A missing
                  measurement stays missing: "0 B free" would invent an emergency. */}
              {!health?.disk ? (
                <span className="text-label text-muted-foreground">Not reported</span>
              ) : health.disk.error ? (
                <span className="text-label text-muted-foreground">Unavailable — {health.disk.error}</span>
              ) : (
                <span className="text-label text-muted-foreground" title={`${formatBytes(health.disk.free_bytes ?? 0)} free of ${formatBytes(health.disk.total_bytes ?? 0)}`}>
                  <span className="tabular-nums text-foreground/80">{Math.round(health.disk.used_pct ?? 0)}%</span>
                  {` · ${formatBytes(health.disk.free_bytes ?? 0)} free`}
                </span>
              )}
            </Row>
          </SettingsCard>

          {/* ── Integrity: the instance's tamper-evidence and key custody. */}
          <SettingsCard icon={ShieldCheck} tint="var(--success)" title="Integrity" compactHeader>
            <Row icon={ScrollText} label="Journal chain" description={journal?.checkpoints ? `${journal.checkpoints} checkpoints` : undefined}>
              {journalPending ? (
                <><Loader2 className="h-3 w-3 animate-spin" /> Verifying…</>
              ) : journal === null ? (
                "Not checked"
              ) : journalOK === false || journal.error ? (
                <span className="text-destructive"><StatusDot status="FAILED" className="mr-1.5" />{journal.error ?? "Verification failed"}</span>
              ) : (
                <><StatusDot status="COMPLETED" className="mr-1.5" />{(journalEntries ?? 0).toLocaleString()} verified</>
              )}
            </Row>
            <Row icon={KeyRound} label="Encryption key" description={health?.encryption_key_source === "generated" ? undefined : keySourceNote(health?.encryption_key_source)}>
              <StatusDot status={health?.encryption_key_source === "generated" ? "BLOCKED" : health?.encryption_key_source ? "COMPLETED" : "PENDING"} className="mr-1.5" />
              <span className={cn("whitespace-nowrap", health?.encryption_key_source === "generated" && "text-warn")}>{keySourceLabel(health?.encryption_key_source)}</span>
              {/* A weakness, not a detail: it stays on the page, not in a hover hint. */}
              {health?.encryption_key_source === "generated" && <span className="block whitespace-normal text-micro text-warn">{keySourceNote("generated")}</span>}
            </Row>
            <Row icon={Archive} label="Backups" description={noBackup ? "Nothing to restore from yet" : undefined}>
              {posture === null ? "Checking…" : noBackup ? <><StatusDot status="BLOCKED" className="mr-1.5" /><span className="text-warn">None recorded</span></> : <><StatusDot status="COMPLETED" className="mr-1.5" />Recorded</>}
            </Row>
            <Row icon={ShieldCheck} label="Keeper" description={keeperHealth && keeperHealth.samples > 0 ? `p95 ${keeperHealth.p95_latency_ms} ms · ${keeperHealth.judge_failures} judge failures` : "Judges every credential read"}>
              {keeper === null ? "Checking…" : keeper.enabled ? <><StatusDot status="COMPLETED" className="mr-1.5" />On · {keeper.deny_count} denied of {keeper.total_requests}</> : <><StatusDot status="BLOCKED" className="mr-1.5" />Off</>}
            </Row>
            <Row icon={Radio} label="Telemetry" description="crewship telemetry on|off">
              <StatusDot status={telemetry?.enabled ? "COMPLETED" : "PENDING"} className="mr-1.5" />
              {telemetry === null ? "Unknown" : telemetry.enabled ? "Enabled" : "Disabled"}
            </Row>
          </SettingsCard>

          {/* ── Licence ── */}
          <SettingsCard icon={BadgeCheck} title="License" compactHeader>
            {license ? (
              <>
                <Row icon={BadgeCheck} label="Edition" description={license.licensee_org || undefined}>
                  <span className="font-medium text-foreground/90">{editionLabel(license.edition)}</span>
                </Row>
                <Row icon={Boxes} label="Crews"><Limit used={stats?.crews} limit={license.max_crews} /></Row>
                <Row icon={Users} label="Members"><Limit used={stats?.users} limit={license.max_members} /></Row>
                <Row icon={Bot} label="Agents per crew"><span className="tabular-nums">{license.max_agents_per_crew > 0 ? `up to ${license.max_agents_per_crew}` : "Unlimited"}</span></Row>
                <Row icon={Sparkles} label="Features">
                  {license.features?.length ? (
                    <span className="font-mono text-micro text-muted-foreground" title={license.features.join(", ")}>{license.features.join(", ")}</span>
                  ) : (
                    <span className="text-label text-muted-foreground">All open-source features</span>
                  )}
                </Row>
                {license.max_crews === 0 && license.max_members === 0 && license.max_agents_per_crew === 0 && (
                  <p className="border-t border-border px-4 py-3 text-label text-muted-foreground">
                    Crews, members and agents are currently unlimited under the open-source edition. Resource licensing may change in future releases.
                  </p>
                )}
              </>
            ) : (
              <div className="space-y-2 p-4"><Skeleton className="h-4 w-full" /><Skeleton className="h-4 w-3/5" /></div>
            )}
          </SettingsCard>

          {/* ── AI helpers: the models behind the judge, the curator and the
              monitors, and whether each one answers. Not in the v67 drawing;
              kept as a product card. */}
          <SettingsCard icon={Bot} tint="var(--info)" title="AI helpers">
            {aux === null ? (
              <div className="space-y-2 p-4"><Skeleton className="h-4 w-full" /><Skeleton className="h-4 w-4/5" /></div>
            ) : aux.subsystems.length === 0 ? (
              <p className="px-4 py-4 text-label text-muted-foreground">No helper models are configured.</p>
            ) : (
              aux.subsystems.map((sub) => (
                <div key={sub.id} className="flex items-center gap-3 border-b border-border px-4 py-3 last:border-b-0" data-slot="admin-aux">
                  <StatusDot status={sub.healthy === false || sub.reachable === false ? "FAILED" : sub.reachable ? "COMPLETED" : "PENDING"} />
                  <span className="min-w-0 flex-1 truncate text-control" title={sub.label}>{sub.label}</span>
                  <span className="max-w-[55%] shrink-0 truncate rounded-md border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-micro text-muted-foreground" title={[sub.provider, sub.model].filter(Boolean).join(" · ")}>
                    {[sub.provider, sub.model].filter(Boolean).join(" · ") || "not set"}
                  </span>
                </div>
              ))
            )}
          </SettingsCard>
        </div>
      </AppearStack>
    </div>
  )
})

// ── pieces ───────────────────────────────────────────────────────────────

/** One compact line (v67): the label with its icon, the value beside it. What
 *  the row used to spell out under the label is its hover hint. */
function Row({ icon: Icon, label, description, children }: { icon: LucideIcon; label: string; description?: string; children: React.ReactNode }) {
  return (
    <div data-slot="admin-row" title={description} className="flex min-h-9 flex-row items-center gap-3 px-4 py-1.5">
      <span className="flex w-36 shrink-0 items-center gap-2 text-control text-muted-foreground">
        <Icon className="size-3.5 shrink-0" aria-hidden />
        <span className="min-w-0 truncate">{label}</span>
      </span>
      {/* One line, like v67: the dot stays beside its text and a long value
          ends in an ellipsis instead of wrapping the row taller. */}
      <span data-slot="admin-row-value" className="min-w-0 flex-1 truncate text-label text-foreground [&>*]:align-middle">{children}</span>
    </div>
  )
}

function Bar({ pct, className }: { pct: number; className?: string }) {
  const reduce = useReducedMotion()
  const p = Math.min(100, Math.max(0, pct))
  return (
    <span className={cn("block h-1.5 overflow-hidden rounded-full bg-muted", className)} aria-hidden>
      <motion.span
        className={cn("block h-full rounded-full", p >= 90 ? "bg-destructive" : p >= 75 ? "bg-warn" : "bg-primary")}
        initial={reduce ? false : { width: 0 }}
        animate={{ width: `${p}%` }}
        transition={{ duration: 0.6, ease: [0.2, 0.7, 0.2, 1] }}
      />
    </span>
  )
}

function Limit({ used, limit }: { used?: number; limit?: number }) {
  if (limit === 0) return <span className="text-micro text-foreground/85">Unlimited</span>
  if (used === undefined) return <Skeleton className="h-3 w-16" />
  return (
    <span className={cn("flex items-center gap-2 text-micro tabular-nums", overLimit(used, limit) ? "text-destructive" : "text-foreground/85")}>
      {limit ? <Bar pct={(used / limit) * 100} className="w-20" /> : null}
      {against(used, limit)}
    </span>
  )
}

/** One capacity figure in the strip: a small icon and label, the count
 *  against its ceiling, and a muted note beside it. */
function Kpi({ icon: Icon, label, used, limit, note, tone, testId }: {
  icon: LucideIcon; label: string; used?: number; limit?: number; note?: string; tone?: "bad" | "live"; testId?: string
}) {
  const over = overLimit(used ?? 0, limit)
  const text = note ?? (limit ? `${Math.max(0, limit - (used ?? 0))} left on this licence` : limit === 0 ? "of ∞" : undefined)
  return (
    <div className="min-w-0 border-border px-4 py-3.5 [&:nth-child(n+3)]:border-t lg:[&:nth-child(n+3)]:border-t-0 [&:not(:first-child)]:border-l [&:nth-child(3)]:border-l-0 lg:[&:nth-child(3)]:border-l" data-slot="admin-meter">
      <small className="flex items-center gap-1.5 text-label text-muted-foreground">
        <Icon className="h-3 w-3" aria-hidden />
        {label}
      </small>
      {used === undefined ? (
        <Skeleton className="mt-1 h-7 w-16" />
      ) : (
        <div className="mt-0.5 flex min-w-0 items-baseline gap-1.5">
          <b className={cn("text-display font-semibold tabular-nums", over || tone === "bad" ? "text-destructive" : tone === "live" ? "text-success" : "text-foreground")} data-testid={testId}>
            {against(used, limit)}
          </b>
          {text && <em className={cn("truncate text-label not-italic", over ? "text-destructive" : "text-muted-foreground")} title={text}>{text}</em>}
        </div>
      )}
    </div>
  )
}

/** A posture finding: its first sentence as the line, the rest on demand. */
function Finding({ finding }: { finding: { key: string; severity: string; message: string } }) {
  const [open, setOpen] = React.useState(false)
  const high = finding.severity === "high"
  const medium = finding.severity === "medium"
  const tint = high ? "var(--destructive)" : medium ? "var(--warn)" : "var(--info)"
  const cut = finding.message.search(/\.\s/)
  const head = cut > 0 ? finding.message.slice(0, cut + 1) : finding.message
  const rest = cut > 0 ? finding.message.slice(cut + 2) : ""
  const action = FINDING_ACTIONS[finding.key]
  return (
    <div data-severity={finding.severity} className="flex items-start gap-3 border-b border-border/60 px-4 py-3 last:border-b-0 max-md:flex-wrap">
      <span className="icon-tile mt-0.5 grid h-7 w-7 shrink-0 place-items-center rounded-lg" style={{ "--ic": tint } as CSSProperties} aria-hidden>
        {high || medium ? <AlertTriangle className="h-3.5 w-3.5" /> : <Info className="h-3.5 w-3.5" />}
      </span>
      <div className="min-w-0 flex-1 max-md:basis-[calc(100%-3rem)]">
        <div className="flex flex-wrap items-center gap-2">
          <StatusPill tone={high ? "danger" : medium ? "warn" : "muted"} label={finding.severity.charAt(0).toUpperCase() + finding.severity.slice(1)} />
          <p className="min-w-0 flex-1 text-label font-medium leading-snug text-foreground">{head}</p>
        </div>
        {rest && (
          <p className={cn("mt-1 text-label leading-relaxed text-muted-foreground", !open && "line-clamp-1")}>{rest}</p>
        )}
        {rest && (
          <button type="button" onClick={() => setOpen(!open)} aria-expanded={open} className="mt-0.5 text-label font-medium text-primary-hover hover:underline">
            {open ? "Less" : "Details"}
          </button>
        )}
      </div>
      {action && (
        <Link href={action.href} data-testid="admin-finding-action"
          className="inline-flex shrink-0 items-center gap-1 rounded-md border border-border px-2 py-1 text-label font-medium text-foreground/90 transition-colors hover:border-primary/50 hover:text-primary-hover">
          {action.label} <ChevronRight className="h-3 w-3" />
        </Link>
      )}
    </div>
  )
}

function formatUsd(v: number): string {
  return v < 0.01 && v > 0 ? "<$0.01" : `$${v.toFixed(2)}`
}

const WEEKDAY = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]
