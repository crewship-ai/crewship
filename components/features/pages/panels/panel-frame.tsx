"use client"

import * as React from "react"
import type { LucideIcon } from "lucide-react"

import { cn } from "@/lib/utils"
import { SectionCard } from "@/components/ui/section-card"
import { PanelMotionStyles, panelMotion } from "@/components/features/pages/panel-motion"
import { PanelActions } from "./panel-actions"
import { ProducerAuthorizationNotice } from "./producer-authorization"
import { isPanelIconName, resolvePanelIcon } from "./panel-icon"
import {
  EM_DASH,
  formatAbsoluteAge,
  formatInstant,
  panelStateWord,
  provenanceProducedAt,
  provenanceRunId,
  toDate,
  type ValueBasis,
} from "./freshness"
import { usePanelLook } from "./panel-look"
import type { PanelProps } from "./types"

/**
 * The panel shell. One card idiom for every schema, copied from the Routines
 * overview (§9b.2): small icon + uppercase tracked label on the left,
 * right-aligned muted status word on the right — and the right-hand word is
 * always the *answer* ("current", "stale", "no data yet"), never a repeat of
 * the label.
 *
 * The shell is `SectionCard`, documented as the canonical container for
 * grouped content inside a page. Pages does not invent a panel shell.
 *
 * **Type comes from the Pages register** (`app/globals.css`, "The Pages
 * register") and never from a pixel value written here. This file is where the
 * four roles a panel is made of are first drawn — `.type-page-label` on the
 * header, `.type-page-meta` on the status word and the age, `.type-page-stamp`
 * on the provenance footer, `.type-page-metric` on the value and on the em dash
 * that stands in for it — so a schema's own component inherits the sizes by
 * rendering into this frame rather than by restating them.
 */
export interface PanelFrameProps extends PanelProps {
  /**
   * The icon this panel's SCHEMA implies — a Gauge for a metric, a table for a
   * table. It is the fallback, not the answer: an author who declared `icon:`
   * in the page spec overrides it below.
   *
   * The override is resolved HERE rather than in each schema's component, for
   * the reason the action bar lives here (§8 rule 5): one place a panel's
   * chrome can come from, and it is ours. It also means every schema — the
   * five that render, the reserved one, the fallbacks — honours the field
   * without any of them being taught about it.
   */
  icon: LucideIcon
  children: React.ReactNode
  /**
   * Overrides the right-hand word. Only the sealed placeholder uses it: that
   * panel has no freshness, because the server sent no data to be fresh about
   * (§11b.14), and "no data yet" would report a permission decision as a
   * producer that has not run.
   */
  statusWord?: string
  /**
   * The sealed placeholder carries no provenance either — the producer's name
   * and run id are exactly the internal vocabulary the seal exists to withhold.
   */
  showProvenance?: boolean
}

export function PanelFrame({
  panel,
  data,
  now,
  publicView = false,
  className,
  icon: schemaIcon,
  children,
  statusWord,
  showProvenance = true,
}: PanelFrameProps) {
  const label = panel.title?.trim() || panel.id
  // §3's icon field. Untrusted text — the server validated it against the
  // closed set on the way in, and this narrows it again on the way out, so a
  // name this build cannot draw costs the schema's own icon rather than an
  // empty header. `data-panel-icon` records which of the two won, next to
  // `data-panel-schema`, so the decision is visible in the DOM.
  //
  // A SEALED panel is exempt, and the exemption is §11b.14 rather than
  // tidiness: that placeholder is a permission decision, the server serialises
  // it as exactly `{panel_id, span, sealed, owner_crew_name}` and sends no
  // icon at all — so an icon arriving on one is a wire that disagrees with the
  // contract, and honouring it would repaint "you may not see this" as a
  // subject the viewer was never told about. The lock wins.
  const sealed = panel.sealed === true
  const Icon = sealed ? schemaIcon : resolvePanelIcon(panel.icon, schemaIcon)
  const iconSource = !sealed && isPanelIconName(panel.icon) ? panel.icon : "schema"
  // Whether anything inside this card is allowed to move (epic #1935). Decided
  // HERE, once, for the same reason the icon and the action bar are: one place
  // a panel's chrome comes from. Every CSS rule in `PANEL_MOTION_CSS` is scoped
  // under this attribute, so a `stale`, `failed`, never-produced or sealed
  // panel has no selector that could paint an animation on it — the freshness
  // contract is enforced structurally rather than by each schema remembering.
  const motion = panelMotion(panel, data)
  const look = usePanelLook()
  if (look === "page") {
    // A metric reads as a figure with its caption under it; everything else is
    // a section under its heading.
    const metric = panel.schema === "metric.v1" && !sealed
    return (
      <section
        data-slot="panel"
        data-panel-id={panel.id}
        data-panel-schema={panel.schema}
        data-panel-icon={iconSource}
        data-panel-state={data.state}
        data-panel-motion={motion.animatable ? "on" : "off"}
        aria-label={label}
        className={cn("flex min-w-0 flex-col", metric ? "gap-1.5" : "gap-4", className)}
      >
        <h2
          data-slot="panel-label"
          className={cn("flex items-center gap-2", metric ? "order-1 text-sm text-muted-foreground" : "text-xl font-bold tracking-tight")}
        >
          {sealed && <Icon className="size-4 text-muted-foreground" aria-hidden="true" />}
          <span className="min-w-0">{label}</span>
          {/* The header counts the panels that are behind. Which one this is
              shows in its age below, and is said here to a screen reader. */}
          <span data-slot="panel-status-word" className={statusWord ? "type-page-meta font-normal text-muted-foreground" : "sr-only"}>
            {statusWord ?? panelStateWord(data.state)}
          </span>
        </h2>
        <PanelMotionStyles />
        {children}
        <div className={cn("flex flex-col gap-3 empty:hidden", metric && "order-2")}>
          <ProducerAuthorizationNotice panel={panel} publicView={publicView} />
          <PanelActions panel={panel} publicView={publicView} />
          {showProvenance ? <PanelUpdated data={data} now={resolveNow(now)} publicView={publicView} /> : null}
        </div>
      </section>
    )
  }
  return (
    <SectionCard
      data-slot="panel"
      data-panel-id={panel.id}
      data-panel-schema={panel.schema}
      data-panel-icon={iconSource}
      data-panel-state={data.state}
      data-panel-motion={motion.animatable ? "on" : "off"}
      className={cn("gap-3 py-4", className)}
      title={
        <span
          data-slot="panel-label"
          className="type-page-label inline-flex items-center gap-1.5 text-foreground/70"
        >
          <Icon className="h-3.5 w-3.5 text-muted-foreground-soft" aria-hidden="true" />
          <span>{label}</span>
        </span>
      }
      actions={
        <span data-slot="panel-status-word" className="type-page-meta text-muted-foreground">
          {statusWord ?? panelStateWord(data.state)}
        </span>
      }
    >
      <div className="flex flex-col gap-3">
        {/* Deduped by React 19 on its `href`, so every panel may declare the
            rule and exactly one copy reaches the head — including on the public
            page and the dashboard strip, which never mount the grid that hoists
            the arrival flash. */}
        <PanelMotionStyles />
        {children}
        {/*
         * The action bar (§8b). It lives in the FRAME rather than in each
         * schema's component for the same reason the confirmation dialog is
         * host chrome (§8 rule 5): there is then exactly one place a button on
         * a panel can come from, and it is ours. `PanelActions` draws nothing
         * unless a `PanelActionsProvider` above it supplied actions for this
         * panel id — which the public grid never does (§7.3.2 rule 1) — and
         * `publicView` refuses a second time regardless.
         */}
        <ProducerAuthorizationNotice panel={panel} publicView={publicView} />
        <PanelActions panel={panel} publicView={publicView} />
        {showProvenance ? <PanelProvenance data={data} now={now} publicView={publicView} /> : null}
      </div>
    </SectionCard>
  )
}

/**
 * The value region. `data-basis` records the §9b.4 distinction in the DOM:
 * `measured` is a number we looked up (including `0`), `none` is the em dash.
 *
 * `dimmed` is the whole of the stale treatment — the value never renders as if
 * it were current, and the age rides beside it.
 */
export function PanelValue({
  basis,
  dimmed = false,
  tone = "normal",
  className,
  children,
}: {
  basis: ValueBasis
  dimmed?: boolean
  tone?: "normal" | "destructive" | "muted"
  className?: string
  children: React.ReactNode
}) {
  // On a page the line under the value says how old it is; grey would read as
  // switched off.
  const look = usePanelLook()
  const fades = dimmed && !(look === "page" && basis === "measured")
  return (
    <div
      data-slot="panel-value"
      data-basis={basis}
      className={cn(
        tone === "destructive" && "text-destructive",
        tone === "muted" && "text-muted-foreground-soft",
        fades && "opacity-60",
        className,
      )}
    >
      {children}
    </div>
  )
}

/**
 * `—` in the destructive tone, plus the failure — but the reason is internal
 * vocabulary (container names, routine slugs, OOM traces), so a public view
 * gets the glyph and the age and nothing else (§7.3.2b).
 *
 * The age rides here rather than only on a stale panel: §7.3.2b is "show the
 * age, hide the reason", and *"a public panel always carries when its data was
 * produced"*. A failed panel is exactly the one an outsider must not read as
 * current, and the provenance footer's bare timestamp does not say how old.
 */
export function FailedValue({
  failure,
  publicView,
  producedAt,
  now,
}: {
  failure?: string | null
  publicView: boolean
  producedAt?: string | Date | null
  now?: Date
}) {
  return (
    <div className="flex flex-col gap-1">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
        <PanelValue basis="none" tone="destructive" className="type-page-metric">
          {EM_DASH}
        </PanelValue>
        {now ? <PanelAge producedAt={producedAt} now={now} /> : null}
      </div>
      {publicView ? (
        <p className="type-page-value text-muted-foreground">Data are not current.</p>
      ) : (
        <p className="type-page-value text-destructive/90">
          {failure?.trim() || "The producer's last run failed."}
        </p>
      )}
    </div>
  )
}

/**
 * `—` plus the sentence that names the next action (§9b.3), dimmed.
 *
 * The dimming is §10b.1: a panel restored by a rollback *"renders dimmed, in a
 * 'waiting for first data' state"*, and this is that state. A rollback is
 * exactly when someone is most likely to believe what they see, so the
 * waiting-for-data panel must not sit at the same contrast as a measured one.
 */
export function NeverProducedValue({ hint }: { hint: string }) {
  return (
    <div className="flex flex-col gap-1">
      <PanelValue
        basis="none"
        tone="muted"
        dimmed
        className="type-page-metric"
      >
        {EM_DASH}
      </PanelValue>
      <p className="type-page-value text-muted-foreground">{hint}</p>
    </div>
  )
}

/**
 * The stale age: an exact elapsed amount and the exact instant. Never "a
 * while ago" — §4 rules that phrasing out, and this component has no way to
 * produce it.
 */
export function PanelAge({
  producedAt,
  now,
}: {
  producedAt?: string | Date | null
  now: Date
}) {
  // On a page the line under the panel says it, once.
  const look = usePanelLook()
  const age = look === "page" ? null : formatAbsoluteAge(producedAt, now)
  if (!age) return null
  return (
    <span data-slot="panel-age" className="type-page-meta text-muted-foreground tabular-nums">
      {age}
    </span>
  )
}

/**
 * Provenance footer (§4.5) — producer, run id, timestamp, server-attached.
 * A public view keeps the timestamp and drops the internal names (§7.3.2b).
 */
export function PanelProvenance({
  data,
  now,
  publicView,
}: {
  data: PanelProps["data"]
  now?: Date
  publicView: boolean
}) {
  const at = toDate(provenanceProducedAt(data.provenance))
  const producer = data.provenance?.producer?.trim()
  const runId = provenanceRunId(data.provenance)?.trim()
  if (!at && !producer && !runId) return null
  return (
    <div
      data-slot="panel-provenance"
      className="type-page-stamp flex flex-wrap items-center gap-x-2 gap-y-0.5 border-t border-border/60 pt-2 text-muted-foreground-soft"
    >
      {!publicView && producer ? <span>{producer}</span> : null}
      {!publicView && runId ? <span>{runId}</span> : null}
      {at ? <span className="tabular-nums">{formatInstant(at, now)}</span> : null}
    </div>
  )
}

/**
 * When a panel was last updated, in the `page` look: one plain line. The
 * producer and its run open from it, for whoever has to find out why.
 */
function PanelUpdated({ data, now, publicView }: { data: PanelProps["data"]; now: Date; publicView: boolean }) {
  const at = toDate(provenanceProducedAt(data.provenance))
  const source = publicView ? [] : [data.provenance?.producer?.trim(), provenanceRunId(data.provenance)?.trim()].filter(Boolean)
  if (!at && source.length === 0) return null
  const behind = data.state === "stale" || data.state === "failed"
  const when = !at ? "Source" : behind ? formatAbsoluteAge(at, now) : `Updated ${formatInstant(at, now)}`
  const tone = cn("type-page-meta tabular-nums", behind ? "text-warn" : "text-muted-foreground")
  if (source.length === 0) return <p data-slot="panel-provenance" className={tone}>{when}</p>
  return (
    <details data-slot="panel-provenance" className={tone}>
      <summary className="w-fit cursor-pointer list-none rounded-sm underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-primary coarse:py-3 [&::-webkit-details-marker]:hidden">{when}</summary>
      <p className="type-page-stamp mt-1 flex flex-wrap gap-x-2 text-muted-foreground">{source.map(part => <span key={part} className="break-all">{part}</span>)}</p>
    </details>
  )
}

/** The clock, injectable so an absolute age is deterministic in a test. */
export function resolveNow(now?: Date): Date {
  return now ?? new Date()
}
