"use client"

/**
 * The Pages data layer — PRD `docs/specs/pages.md` §11 / §11b (wire), §4
 * (freshness), §9b (what the shell needs to say).
 *
 * React Query, `apiFetch`, `[resource, workspaceId, params?]` keys, and
 * `useRealtimeEvent` + `invalidateQueries` rather than polling — the
 * convention documented in CONTRIBUTING.md ("Frontend data fetching"), with
 * `hooks/use-inbox.ts` as the reference implementation.
 *
 * Two properties of this file are deliberate:
 *
 *  1. **Every normaliser is a pure exported function.** The panels are already
 *     tested against fixtures; what is left to get wrong is the translation
 *     from the wire into `PanelSpec` / `PanelSnapshot`, and the arithmetic
 *     behind "3 stale". Both are testable without rendering anything.
 *
 *  2. **It is tolerant on read and exact on meaning.** The API is being built
 *     in parallel (issue #1937) and §11b pins the shapes that matter —
 *     provenance is nested, SLA is `sla_seconds`, `never_produced` is a state
 *     the SERVER sends — but not the envelope around a list, nor the key the
 *     payload rides under. Where the PRD is silent this reads several shapes;
 *     where the PRD speaks it reads exactly one. What it never does is INVENT
 *     freshness: a state the server did not send stays unknown, and an unknown
 *     state is never counted as fresh (§9b.4 — `0` is measured, `—` is no
 *     basis to compute, and there is no third glyph).
 */

import { useCallback, useMemo, useRef } from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"

import { apiFetch } from "@/lib/api-fetch"
import { bareOrKeyedListAnswer } from "@/lib/list-answer"
import { useSessionSafe } from "@/hooks/use-auth"
import {
  useRealtimeChannelSafe,
  useRealtimeEventSafe,
  useRealtimeStatusSafe,
} from "@/hooks/use-realtime"
import { pageLiveness, type PageLiveness } from "@/components/features/pages/live-indicator"
import type { PageRuleOnHoldWire } from "@/lib/pages/editor-contract"
import { isCraftApp } from "@/lib/mooring/craft-apps"
import {
  normalizePanelActions,
  type PageAction,
} from "@/components/features/pages/panels/panel-actions"
import {
  PANEL_STATES,
  type PanelSnapshot,
  type PanelSpec,
  type PanelState,
} from "@/components/features/pages/panels/types"

// ── The wire (§11b) ────────────────────────────────────────────────────────

/** §11b.4: provenance is a NESTED object, never flat fields. */
export interface WireProvenance {
  producer?: string | null
  run_id?: string | null
  produced_at?: string | null
}

export interface WirePanel {
  id?: string | null
  schema?: string | null
  title?: string | null
  /** `crew/<slug>` — the permission anchor, not a label (§10 `page_panels`). */
  owner?: string | null
  producer?: string | null
  /** §11b.3: `sla_seconds` on the wire. `sla` ("30s") is YAML sugar. */
  sla_seconds?: number | null
  sla?: string | number | null
  /** 1..12, consumed by the grid (§9). */
  span?: number | null
  /** §7.3.2 rule 2: opts this panel into a published page. Read so an edit
   *  round-trips it — a field the editor drops is a field a save deletes. */
  public?: boolean | null
  /** §11b.14: a panel the viewer may not see arrives as EXACTLY
   *  `{panel_id, span, sealed, owner_crew_name}`. Present-and-true rather than
   *  inferred from missing fields, so a serialisation bug can never be
   *  mistaken for a permission decision. */
  sealed?: boolean | null
  /** A closed name from internal/pages/icons.go; unknown falls back per schema. */
  icon?: string | null
  /**
   * The tab this panel renders under (internal/pages/tabs.go). Absent on a page
   * that declares none, which is every page that existed before tabs did.
   *
   * It rides on the SEALED placeholder too, and deliberately: a tab is a
   * property of the page, so a tab whose panels are all foreign to this viewer
   * still has to appear on their bar (§2.3 — the page has the same shape for
   * everyone).
   */
  tab?: string | null
  panel_id?: string | null
  owner_crew_name?: string | null
  /** #5260: the agent producer awaits the owner's authorization. */
  producer_authorization?: { producer?: unknown; can_authorize?: unknown } | null
  /** §11b.8: four states, and the SERVER sends `never_produced`. */
  state?: string | null
  /** The payload. §11 does not fix the key; `data` is what the CLI's
   *  acceptance fixture uses, `payload` is what the column is called. */
  data?: unknown
  payload?: unknown
  provenance?: WireProvenance | null
  /** The failure reason (`pages.Verdict.Reason`). Internal vocabulary — the
   *  panel components already refuse to render it in a public view (§7.3.2b). */
  failure?: string | null
  reason?: string | null
  /**
   * §8b.1: `[{id, kind, label, style?, confirm?, inputs?, ref?, target?}]`.
   *
   * Typed `unknown` on purpose. `normalizePanelActions` copies field by field
   * onto a fresh object, so a `routine` a spec or an agent smuggled onto the
   * wire has nowhere to land — and declaring a `WireAction` interface here
   * would invite somebody to add that field to it. §8b.2: the button posts an
   * action id, and the SERVER resolves what it runs.
   */
  actions?: unknown
  /**
   * §12 v1.1: the event that RUNS this panel's producer — `on:wake` or
   * `on:panels-changed` (internal/pages/refresh.go). A trigger, not a hint:
   * the client does nothing with it except show it, because the server owns
   * the firing and a page holds nothing to poll.
   *
   * It arrives only for a caller who may EDIT the spec, alongside `wake` and
   * `actions` — the authored half. It is here rather than left off the type
   * because the editor round-trips this document, and a field the client
   * cannot see is a field the next save deletes, taking the `automations` row
   * that makes the trigger real with it.
   */
  refresh?: string | null
}

export interface WirePage {
  created_by_test?: boolean
  /** An agent created it in a chat; absent when that is not recorded. */
  created_by_agent?: boolean
  /** This person may change the Page (detail only); an administrator who only reads it gets false. */
  can_edit?: boolean
  archived?: boolean
  archived_at?: string
  /** The panels carry their authored half: rules, actions and `public`. */
  authored?: boolean
  /** Rules that wait for somebody to allow them; only for a caller who may edit the page. */
  rules_on_hold?: readonly PageRuleOnHoldWire[]
  /** The server could not read that list, so its absence does not mean that no rule waits. */
  rules_on_hold_unavailable?: boolean
  native_craft_application?: string
  /** Explicit server classification, independent of folder or owner. */
  private_audience?: boolean
  has_document?: boolean
  /** Proposed (FE-REQ-F5-6): the Page stores a native Slides deck. Absent today. */
  has_slides?: boolean
  /** The Page stores a GridCraft workbook (read-only preview in the browser). */
  has_workbook?: boolean
  /** The Page carries a version head: project, dashboard, word or sheet. */
  artifact_kind?: string
  /** What the selected project version is beyond its kind: an interactive App or a design system (#5152). */
  artifact_profile?: string
  artifact_has_data?: boolean
  /** The version shared with readers; absent when nothing is shared. */
  artifact_shared_version?: number
  has_mooring?: boolean
  /** Protocol-backed collaboration storage; never infer the legacy pilot. */
  has_collaboration?: boolean
  collaboration_format?: string | null
  /** A published application exists. See `has_project` for source that is not published yet. */
  has_application?: boolean
  has_artifact_project?: boolean
  /**
   * Application source exists — a draft, whether or not anything has been
   * published from it. The two are different questions, and the review
   * screen needs this one: a first publication has no live application, so
   * `has_application` is false while the whole candidate is what must be read.
   */
  has_project?: boolean
  publication_version?: number
  id?: string | null
  slug?: string | null
  name?: string | null
  description?: string | null
  /** `crew/<slug>` or `user/<id>` — §10 stores one of the two. */
  owner?: string | null
  owner_crew_slug?: string | null
  owner_crew_name?: string | null
  /**
   * Every path by which the CALLER reaches this page — `owner`, `role`,
   * `crew:<slug>`, `panel_crew:<slug>`, `grant` (collections analysis §7,
   * P0b). Says nothing about anyone else. Optional because the server side is
   * landing separately: a list without it is an older server, not a page
   * nobody reaches, and everything that reads it has to tell the two apart.
   */
  reach?: string[] | null
  /** An array on the detail route; a count on the index (both are read). */
  panels?: WirePanel[] | number | null
  panel_count?: number | null
  /** Per-state panel counts, when the index sends a rollup instead of panels. */
  panel_states?: Partial<Record<PanelState, number>> | null
  /** §10b.5d says the index returns "the stale count" — the Dashboard strip is
   *  described as a read-only view over data the page index already returns.
   *  These flat fields are that count, in the shape a handler is most likely to
   *  write it if it does not send a nested rollup. */
  stale_panels?: number | null
  failed_panels?: number | null
  never_produced_panels?: number | null
  fresh_panels?: number | null
  /** When the index sends the page's own worst-case verdict. */
  state?: string | null
  /** Newest payload across the page's panels. Distinct from `updated_at`,
   *  which §10 defines as the SPEC's mtime — a page whose spec was edited
   *  today has not necessarily received data today. */
  last_produced_at?: string | null
  updated_at?: string | null
  /**
   * The folder this page is filed in, or null (#2527). Absent on a server
   * that predates folders — and an absent field is not an empty folder: the
   * rail reads `folder === undefined` on every row as "this server does not
   * say", and groups by owner instead.
   */
  folder?: WirePageFolderRef | null
  /**
   * The page's membership version — bumped on every move in or out of a
   * folder. A move sends it back and the server refuses a stale one with a
   * 409, so two people cannot both file the same page on the strength of a
   * list neither has refreshed.
   */
  can_move?: boolean
  can_remove_from_folder?: boolean
  pages_version?: number | null
  /**
   * The page's own avatar (#2563): a crew icon name and a crew palette key,
   * "" for none. Optional only because an older server sends neither; a
   * missing field and "" both draw the default page glyph in no colour.
   */
  icon?: string | null
  color?: string | null
}

/** The folder as it rides on a page row: enough to draw the header, no more. */
export interface WirePageFolderRef {
  slug?: string | null
  name?: string | null
  icon?: string | null
  color?: string | null
}

// ── Normalising ────────────────────────────────────────────────────────────

const STATE_SET: ReadonlySet<string> = new Set<string>(PANEL_STATES)

/** Untrusted string in, `PanelState` or null out. Never guesses. */
export function toPanelState(value: unknown): PanelState | null {
  return typeof value === "string" && STATE_SET.has(value) ? (value as PanelState) : null
}

/**
 * Severity order for the page's own verdict: the worst panel is what the
 * index reports. `failed` outranks `stale` because a producer that ran and
 * failed is a stated fault, while stale is an inference from the clock;
 * `never_produced` outranks `fresh` because a page with an empty panel is not
 * finished being set up.
 */
const STATE_RANK: Record<PanelState, number> = {
  failed: 3,
  stale: 2,
  never_produced: 1,
  fresh: 0,
}

export function worstPanelState(states: readonly (PanelState | null)[]): PanelState | null {
  let worst: PanelState | null = null
  for (const s of states) {
    if (!s) continue
    if (worst === null || STATE_RANK[s] > STATE_RANK[worst]) worst = s
  }
  return worst
}

function trimmed(value: unknown): string | null {
  return typeof value === "string" && value.trim() !== "" ? value.trim() : null
}

function spanOf(raw: WirePanel): number {
  const n = typeof raw.span === "number" ? Math.trunc(raw.span) : 0
  // `DefaultSpan = 12` (internal/pages/spec.go): a panel that declares no span
  // takes the full width. Zero would render a panel with no width at all.
  if (!Number.isFinite(n) || n <= 0) return 12
  return Math.min(12, n)
}

function slaSecondsOf(raw: WirePanel): number | undefined {
  if (typeof raw.sla_seconds === "number" && Number.isFinite(raw.sla_seconds)) {
    return raw.sla_seconds
  }
  if (typeof raw.sla === "number" && Number.isFinite(raw.sla)) return raw.sla
  return undefined
}

/** One panel, split into the two halves the renderer takes (§6: spec, payload). */
export interface PanelView {
  spec: PanelSpec
  snapshot: PanelSnapshot
  /** The declared producer — shown when nothing has ever been pushed. */
  producer: string | null
  /**
   * The tab this panel renders under, or null.
   *
   * On `PanelView` rather than on `spec`, because the panel components never
   * see it: which screen a panel is on is a property of the PAGE's layout, the
   * same kind of thing as its position in the list. `page-view.tsx` groups by
   * it; nothing inside a panel is allowed to care.
   */
  tab: string | null
  /**
   * The panel's declared refresh trigger, or null — `on:wake` /
   * `on:panels-changed` (§12 v1.1).
   *
   * On `PanelView` rather than on `spec`, for the reason `tab` is: the panel
   * components never see it. It is not a rendering instruction and it is not
   * state; it says what makes the producer run, which is a fact about the page
   * an editor and a footer can show and nothing inside a panel may act on.
   *
   * Null on a SEALED panel whatever the wire said, like `actions`: the
   * placeholder's shape is fixed at `{panel_id, span, sealed, owner_crew_name,
   * tab}` (§11b.14), and a trigger arriving beside one is a serialisation bug.
   */
  refresh: string | null
  /** Server-computed, or null when this build could not read one. */
  state: PanelState | null
  /**
   * The panel's declared buttons (§8b). Always an array — a panel with no
   * actions has zero of them, never `undefined`, so no caller has to decide
   * what a missing list means.
   *
   * A SEALED panel gets an empty list whatever the wire said. §11b.14 fixes
   * its serialisation as `{panel_id, span, sealed, owner_crew_name}` and
   * nothing else; an action arriving alongside that is either a serialisation
   * bug or an attempt to put a button on a panel the viewer was refused, and
   * both answers are the same.
   */
  actions: PageAction[]
  /**
   * A panel the viewer may not see (§7.1 rule 2, §11b.14). The server has
   * already removed everything but the id, the grid slot and the owning crew's
   * name, so this is not a hint — it is the whole panel.
   *
   * The renderer keys on `sealed` being TRUE, never on a field being absent.
   * §11b.14 requires it that way so a serialisation bug can never be mistaken
   * for a permission decision, and the inverse matters just as much: before
   * this existed, a sealed panel fell through to the unknown-schema fallback
   * and told the reader "this version of Crewship does not render `` panels",
   * which is the Grafana failure mode §2.3 exists to prevent.
   */
}

function toProducerAuthorization(raw: WirePanel["producer_authorization"]): PanelSpec["producer_authorization"] {
  if (!raw || typeof raw !== "object") return null
  const producer = typeof raw.producer === "string" ? raw.producer.trim() : ""
  if (!producer) return null
  return { producer, can_authorize: raw.can_authorize === true }
}

export function toPanelView(raw: WirePanel, index = 0): PanelView {
  const sealed = raw.sealed === true
  const id = trimmed(raw.id) ?? trimmed(raw.panel_id) ?? `panel-${index + 1}`
  const state = toPanelState(raw.state)
  const payload = raw.data !== undefined ? raw.data : raw.payload
  const prov = raw.provenance ?? null
  return {
    spec: {
      id,
      // Untrusted on purpose: the registry narrows it, and an unknown schema
      // costs one panel rather than the page (§9).
      schema: typeof raw.schema === "string" ? raw.schema : "",
      title: trimmed(raw.title) ?? undefined,
      owner: trimmed(raw.owner),
      span: spanOf(raw),
      sla_seconds: slaSecondsOf(raw),
      // Carried on the SPEC, not beside it: page-view.tsx passes
      // `panel={panel.spec}` to the registry, so a flag anywhere else
      // never reaches the component that has to key on it (§11b.14).
      // The author's chosen glyph. Untrusted here on purpose: PanelFrame
      // narrows it through a Set and falls back to the schema's own icon, so an
      // unknown name costs the header nothing and never renders blank.
      icon: trimmed(raw.icon),
      sealed,
      owner_crew_name: trimmed(raw.owner_crew_name),
      producer_authorization: sealed ? null : toProducerAuthorization(raw.producer_authorization),
    },
    snapshot: {
      // A state this build cannot read is NOT reported as fresh. `never_produced`
      // is the honest fallback: it renders the em dash plus the sentence that
      // says how to make data arrive, which is true of a panel we know nothing
      // about (§9b.3, §9b.4).
      state: state ?? "never_produced",
      payload: payload === undefined ? null : payload,
      provenance: prov
        ? {
            producer: trimmed(prov.producer),
            run_id: trimmed(prov.run_id),
            produced_at: trimmed(prov.produced_at),
          }
        : null,
      failure: trimmed(raw.failure) ?? trimmed(raw.reason),
    },
    producer: trimmed(raw.producer),
    tab: trimmed(raw.tab),
    refresh: sealed ? null : trimmed(raw.refresh),
    state,
    actions: sealed ? [] : normalizePanelActions(raw.actions),
  }
}

// ── Tabs (internal/pages/tabs.go) ──────────────────────────────────────────

/**
 * One tab, as the bar and the grid consume it.
 *
 * `state` is what makes this more than a grouping. A tab HIDES panels, and §4
 * is the whole claim of this feature: a panel that stops reporting says so. A
 * failed panel on the third tab would be perfectly silent, so every tab carries
 * the worst state of its own panels and the bar draws it — with a glyph, never
 * with colour alone (§3).
 */
export interface PageTabView {
  /** What `?tab=` carries. Derived from the name; see `tabSlug`. */
  id: string
  /** The tab name exactly as authored. */
  name: string
  /** This tab's panels, in spec order. */
  panels: PanelView[]
  /**
   * The worst state among this tab's panels, or null when none of them carries
   * a readable one — which is what a tab of only SEALED panels looks like, and
   * it is honest: the server sends no state for a panel this viewer may not
   * see, so the bar says nothing about it rather than guessing `fresh`.
   */
  state: PanelState | null
}

/**
 * A tab name as a URL-safe id, so a link opens on the right tab.
 *
 * Accents are folded away for the URL only — `Síť` addresses as `sit` — because
 * a query string full of percent-escapes is not a link anybody pastes. The bar
 * still draws the name the author wrote; nothing here changes what is
 * displayed. A name with nothing ASCII in it keeps its own lowercased form,
 * which URLSearchParams escapes on the way out and decodes on the way back.
 */
export function tabSlug(name: string): string {
  const folded = name
    .normalize("NFD")
    .replace(/[\u0300-\u036f]/g, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
  return folded || name.trim().toLowerCase()
}

/**
 * The page's tabs in bar order, with every panel on exactly one of them.
 *
 * This mirrors `pages.Tabs` (internal/pages/tabs.go) and the two are tested in
 * the same terms, because a client that grouped differently from the server's
 * own idea of the page would put a panel on a tab nobody declared:
 *
 *  · Bar order is FIRST APPEARANCE in the panel list — the spec is read top to
 *    bottom and the page is drawn the way it reads (§9).
 *  · A panel with no tab lands on the FIRST tab. That is what makes "adding a
 *    tab is one word" true: declaring one on a single panel of an existing page
 *    has to produce a working page rather than an error or a lost panel.
 *  · A page where nothing declares a tab returns an empty list: no bar, and the
 *    grid renders exactly as it did before tabs existed.
 */
export function derivePageTabs(panels: readonly PanelView[]): PageTabView[] {
  const order: string[] = []
  const index = new Map<string, number>()
  for (const panel of panels) {
    const name = panel.tab
    if (!name || index.has(name)) continue
    index.set(name, order.length)
    order.push(name)
  }
  if (order.length === 0) return []

  const ids = new Set<string>()
  const tabs: PageTabView[] = order.map((name) => {
    // Two names can fold to the same slug ("Síť" and "Sit"). The bar still
    // shows both; the second one takes a suffixed id so a link addresses
    // exactly one of them rather than whichever came first.
    const base = tabSlug(name)
    let id = base
    for (let n = 2; ids.has(id); n += 1) id = `${base}-${n}`
    ids.add(id)
    return { id, name, panels: [], state: null }
  })

  for (const panel of panels) {
    const at = panel.tab ? (index.get(panel.tab) ?? 0) : 0
    tabs[at].panels.push(panel)
  }
  for (const tab of tabs) {
    tab.state = worstPanelState(tab.panels.map((p) => p.state))
  }
  return tabs
}

/** Per-state panel tally for one page. `unknown` is its own bucket. */
export type PanelTally = Record<PanelState, number> & { unknown: number; total: number }

function emptyTally(): PanelTally {
  return { fresh: 0, stale: 0, failed: 0, never_produced: 0, unknown: 0, total: 0 }
}

/** A page as every Pages surface consumes it. */
export interface PageView {
  createdByTest?: boolean
  /** Recorded as created by an agent; false or absent means unknown, not "by a person". */
  createdByAgent?: boolean
  archived?: boolean
  archivedAt?: string
  nativeCraftApplication?: string
  /** Actual validated wire ID only; never the legacy slug-derived row key. */
  immutablePageId?: string
  /** Unknown on legacy servers; never infer from ownership or folder. */
  privateAudience?: boolean
  /** Confirmed native Document descriptor; missing means a legacy Page. */
  hasDocument?: boolean
  /** Confirmed native Slides descriptor; only read when the Slides editor mount flag is on. */
  hasSlides?: boolean
  /** Confirmed GridCraft workbook storage; the Page renders the read-only workbook preview. */
  hasWorkbook?: boolean
  /** A published application exists (`has_application`); a Page without one is static. */
  hasApplication?: boolean
  /** Versioned artifact kind from the version head; undefined for any other Page. */
  artifactKind?: "project" | "word" | "sheet" | "dashboard" | "slides" | "design" | "file"
  /** From the same selected manifest as `artifactKind`: an App that runs its own scripts, or a design system. */
  artifactProfile?: "interactive" | "design_system"
  /** The version this person may open declares data collections. */
  artifactHasData?: boolean
  /** The version readers see; undefined when nothing is shared. */
  artifactSharedVersion?: number
  hasMooring?: boolean
  hasCollaboration?: boolean
  collaborationFormat?: string | null
  id: string
  slug: string
  name: string
  description: string | null
  /** `crew/<slug>` as authored — the facet key. */
  ownerRef: string | null
  /** What the OWNER facet prints. */
  ownerLabel: string | null
  /** The caller's `reach`, or null when the server did not send one. */
  reach: string[] | null
  /** Present on the detail route; null on an index that sent only counts. */
  panels: PanelView[] | null
  tally: PanelTally
  /** The page's worst panel state, or null when no panel state is known. */
  state: PanelState | null
  /** Newest payload across the page, in the sense of §4 — not the spec's mtime. */
  lastProducedAt: Date | null
  updatedAt: Date | null
  /**
   * The folder the page is filed in; null when unfiled; `undefined` when the
   * server sent no `folder` field at all — an older server, not an empty
   * folder, and the rail tells the two apart (#2527).
   */
  folder: PageFolderRef | null | undefined
  /** The membership version a move must send back, or null when unknown. */
  canMove?: boolean
  canRemoveFromFolder?: boolean
  pagesVersion: number | null
  /** The page's avatar (#2563): a crew icon name, or null for the default glyph. */
  icon: string | null
  /** A crew palette key, or null for no colour. Never encodes state. */
  color: string | null
}

/** A folder reference as every Pages surface consumes it (#2527). */
export interface PageFolderRef {
  slug: string
  name: string
  icon: string | null
  color: string | null
}

export function toPageFolderRef(raw: WirePageFolderRef | null | undefined): PageFolderRef | null {
  if (!raw || typeof raw !== "object") return null
  const slug = trimmed(raw.slug)
  if (!slug) return null
  return {
    slug,
    name: trimmed(raw.name) ?? slug,
    icon: trimmed(raw.icon),
    color: trimmed(raw.color),
  }
}

function toDate(value: unknown): Date | null {
  const s = trimmed(value)
  if (!s) return null
  const d = new Date(s)
  return Number.isFinite(d.getTime()) ? d : null
}

function ownerLabelOf(raw: WirePage): string | null {
  const name = trimmed(raw.owner_crew_name)
  if (name) return name
  const slug = trimmed(raw.owner_crew_slug)
  if (slug) return slug
  const ref = trimmed(raw.owner)
  if (!ref) return null
  // "crew/lookout" reads as "lookout" in a facet list; the prefix is the same
  // on every row and spends width saying nothing.
  const cut = ref.indexOf("/")
  return cut >= 0 ? ref.slice(cut + 1) || ref : ref
}

function reachOf(raw: WirePage): string[] | null {
  if (!Array.isArray(raw.reach)) return null
  return raw.reach.map(trimmed).filter((r): r is string => r != null)
}

function ownerRefOf(raw: WirePage): string | null {
  const ref = trimmed(raw.owner)
  if (ref) return ref
  const slug = trimmed(raw.owner_crew_slug)
  return slug ? `crew/${slug}` : null
}

export function toPageView(raw: WirePage): PageView {
  const panels = Array.isArray(raw.panels) ? raw.panels.map(toPanelView) : null
  const tally = emptyTally()

  if (panels) {
    tally.total = panels.length
    for (const p of panels) {
      if (p.state) tally[p.state] += 1
      else tally.unknown += 1
    }
  } else {
    // No panels on the wire: take the rollup if there is one, and let the
    // remainder stay `unknown` rather than assuming the rest are fine.
    const counts: Partial<Record<PanelState, number>> = {
      ...(raw.panel_states ?? {}),
    }
    // Flat fields fill in only what the nested rollup did not say, so a server
    // sending both cannot double-count.
    const flat: Array<[PanelState, number | null | undefined]> = [
      ["fresh", raw.fresh_panels],
      ["stale", raw.stale_panels],
      ["failed", raw.failed_panels],
      ["never_produced", raw.never_produced_panels],
    ]
    for (const [state, n] of flat) {
      if (counts[state] === undefined && typeof n === "number") counts[state] = n
    }
    const declared =
      typeof raw.panel_count === "number"
        ? raw.panel_count
        : typeof raw.panels === "number"
          ? raw.panels
          : 0
    let known = 0
    for (const s of PANEL_STATES) {
      const n = counts[s]
      if (typeof n === "number" && n > 0) {
        tally[s] = n
        known += n
      }
    }
    tally.total = Math.max(declared, known)
    tally.unknown = Math.max(0, tally.total - known)
  }

  const fromPanels = panels ? worstPanelState(panels.map((p) => p.state)) : null
  const fromRollup = worstPanelState(PANEL_STATES.filter((s) => tally[s] > 0))
  const state = fromPanels ?? toPanelState(raw.state) ?? fromRollup

  const producedAts = panels
    ? panels.map((p) => toDate(p.snapshot.provenance?.produced_at)).filter((d): d is Date => d != null)
    : []
  const newest = producedAts.length
    ? new Date(Math.max(...producedAts.map((d) => d.getTime())))
    : toDate(raw.last_produced_at)

  const slug = trimmed(raw.slug) ?? ""
  return {
    id: trimmed(raw.id) ?? slug,
    createdByTest: raw.created_by_test === true,
    ...(raw.created_by_agent === true ? { createdByAgent: true } : {}),
    archived: raw.archived === true,
    archivedAt: typeof raw.archived_at === "string" && raw.archived_at ? raw.archived_at : undefined,
    immutablePageId: typeof raw.id === "string" && /^[A-Za-z0-9_-]{1,128}$/.test(raw.id) ? raw.id : undefined,
    hasDocument: raw.has_document === true,
    privateAudience: typeof raw.private_audience === "boolean" ? raw.private_audience : undefined,
    hasSlides: raw.has_slides === true,
    hasWorkbook: raw.has_workbook === true,
    hasApplication: raw.has_application === true,
    ...(isCraftApp(raw.native_craft_application) ? { nativeCraftApplication: raw.native_craft_application } : {}),
    ...(raw.artifact_kind === "project" || raw.artifact_kind === "word" || raw.artifact_kind === "sheet" || raw.artifact_kind === "dashboard" || raw.artifact_kind === "slides" || raw.artifact_kind === "design" || raw.artifact_kind === "file" ? { artifactKind: raw.artifact_kind } : {}),
    ...(raw.artifact_profile === "interactive" || raw.artifact_profile === "design_system" ? { artifactProfile: raw.artifact_profile } : {}),
    ...(raw.artifact_has_data === true ? { artifactHasData: true } : {}),
    ...(Number.isSafeInteger(raw.artifact_shared_version) && raw.artifact_shared_version! > 0 ? { artifactSharedVersion: raw.artifact_shared_version } : {}),
    hasMooring: raw.has_mooring === true,
    hasCollaboration: raw.has_collaboration === true,
    collaborationFormat: raw.collaboration_format,
    slug,
    name: trimmed(raw.name) ?? slug,
    description: trimmed(raw.description),
    ownerRef: ownerRefOf(raw),
    ownerLabel: ownerLabelOf(raw),
    reach: reachOf(raw),
    panels,
    tally,
    state,
    lastProducedAt: newest,
    updatedAt: toDate(raw.updated_at),
    folder: raw.folder === undefined ? undefined : toPageFolderRef(raw.folder),
    ...(raw.can_move === undefined ? {} : { canMove: raw.can_move === true }),
    ...(raw.can_remove_from_folder === undefined ? {} : { canRemoveFromFolder: raw.can_remove_from_folder === true }),
    pagesVersion:
      typeof raw.pages_version === "number" && Number.isFinite(raw.pages_version)
        ? raw.pages_version
        : null,
    icon: trimmed(raw.icon),
    color: trimmed(raw.color),
  }
}

/**
 * The list envelope. §11 fixes the route and not the wrapper, and this repo
 * has both conventions in it — `/api/v1/agents` returns a bare array,
 * `/api/v1/inbox` returns `{rows}`. Reading either is three lines; guessing
 * wrong is a surface that renders nothing and looks like an empty workspace.
 */
export function normalizePageList(body: unknown): WirePage[] {
  if (Array.isArray(body)) return body as WirePage[]
  if (body && typeof body === "object") {
    const rec = body as Record<string, unknown>
    for (const key of ["pages", "rows", "items", "data"]) {
      if (Array.isArray(rec[key])) return rec[key] as WirePage[]
    }
  }
  return []
}

/** The detail route may wrap the record the same way. */
export function normalizePage(body: unknown): WirePage | null {
  if (!body || typeof body !== "object") return null
  const rec = body as Record<string, unknown>
  if (typeof rec.slug === "string" || Array.isArray(rec.panels)) return rec as WirePage
  const inner = rec.page
  if (inner && typeof inner === "object") return inner as WirePage
  return null
}

// ── What the shell says (§9b.2) ────────────────────────────────────────────

function sameDay(a: Date, b: Date): boolean {
  return (
    a.getFullYear() === b.getFullYear() &&
    a.getMonth() === b.getMonth() &&
    a.getDate() === b.getDate()
  )
}

export interface PagesSummary {
  /** Every page the viewer may see. */
  total: number
  /** Pages carrying at least one panel past its SLA. */
  stalePages: number
  /** Panels past their SLA, across every page. */
  stalePanels: number
  /** Pages that received a payload today. */
  updatedToday: number
  /** Pages with a failed panel, or one nothing has ever been pushed to. */
  needsAttention: number
  failedPanels: number
  neverProducedPanels: number
  /** False when no page carried a readable state — nothing may be claimed. */
  hasFreshnessBasis: boolean
}

export function summarisePages(pages: readonly PageView[], now: Date = new Date()): PagesSummary {
  const s: PagesSummary = {
    total: pages.length,
    stalePages: 0,
    stalePanels: 0,
    updatedToday: 0,
    needsAttention: 0,
    failedPanels: 0,
    neverProducedPanels: 0,
    hasFreshnessBasis: false,
  }
  for (const p of pages) {
    if (p.state !== null) s.hasFreshnessBasis = true
    if (p.tally.stale > 0) s.stalePages += 1
    s.stalePanels += p.tally.stale
    s.failedPanels += p.tally.failed
    s.neverProducedPanels += p.tally.never_produced
    if (p.tally.failed > 0 || p.tally.never_produced > 0) s.needsAttention += 1
    if (p.lastProducedAt && sameDay(p.lastProducedAt, now)) s.updatedToday += 1
  }
  return s
}

// ── Filtering (§9b.1) ──────────────────────────────────────────────────────

/** Facet state. Both facets are MULTI-select (#1776 — that is the whole point). */
export interface PageFilters {
  states: PanelState[]
  owners: string[]
  /** Only pages reached through a grant and nothing else — "shared with me". */
  shared: boolean
}

export const EMPTY_PAGE_FILTERS: PageFilters = { states: [], owners: [], shared: false }

export function pageFilterCount(f: PageFilters): number {
  return f.states.length + f.owners.length + (f.shared ? 1 : 0)
}

/**
 * "Shared with me" is a reach that is ONLY a grant. A page I also reach as
 * its owner, through a role or through a crew is mine to see regardless of
 * the grant, so it is not the thing this facet looks for. A server that did
 * not send `reach` cannot answer the question, and the answer to a question
 * that cannot be asked is "no", never "everything".
 */
export function isSharedWithMe(page: PageView): boolean {
  return page.reach != null && page.reach.length > 0 && page.reach.every((r) => r === "grant")
}

/** Whether ANY page in the list carries a reach — i.e. the server sends one. */
export function hasReach(pages: readonly PageView[]): boolean {
  return pages.some((p) => p.reach != null)
}

export function togglePageFilter<T extends string>(list: readonly T[], value: T): T[] {
  return list.includes(value) ? list.filter((v) => v !== value) : [...list, value]
}

/**
 * A page matches a STATUS pick when ANY of its panels is in that state — not
 * when its worst state happens to equal it. "Stale" means "show me what has
 * gone quiet", and a page with one stale panel among nine fresh ones is
 * exactly that; ranking it as `failed` because a tenth panel also broke would
 * hide it from the filter that was looking for it.
 */
export function matchesPageFilters(
  page: PageView,
  filters: PageFilters,
  search: string,
): boolean {
  const q = search.trim().toLowerCase()
  if (q) {
    // The folder's name is in the haystack too: "ops" finds every page filed
    // under Ops, and the rail opens that folder to them (#2527).
    const hay = [page.name, page.slug, page.description ?? "", page.ownerLabel ?? "", page.folder?.name ?? ""]
      .join(" ")
      .toLowerCase()
    if (!hay.includes(q)) return false
  }
  if (filters.states.length > 0) {
    const hit = filters.states.some((s) => page.tally[s] > 0)
    if (!hit) return false
  }
  if (filters.owners.length > 0) {
    if (!page.ownerRef || !filters.owners.includes(page.ownerRef)) return false
  }
  if (filters.shared && !isSharedWithMe(page)) return false
  return true
}

/** How many pages each STATUS option would match, computed over the whole set. */
export function stateFacetCounts(pages: readonly PageView[]): Record<PanelState, number> {
  const counts: Record<PanelState, number> = { fresh: 0, stale: 0, failed: 0, never_produced: 0 }
  for (const p of pages) {
    for (const s of PANEL_STATES) {
      if (p.tally[s] > 0) counts[s] += 1
    }
  }
  return counts
}

export interface OwnerFacet {
  ref: string
  label: string
  count: number
}

/** The OWNER facet, derived from the loaded pages — no second fetch. */
export function ownerFacets(pages: readonly PageView[]): OwnerFacet[] {
  const map = new Map<string, OwnerFacet>()
  for (const p of pages) {
    if (!p.ownerRef) continue
    const cur = map.get(p.ownerRef)
    if (cur) cur.count += 1
    else map.set(p.ownerRef, { ref: p.ownerRef, label: p.ownerLabel ?? p.ownerRef, count: 1 })
  }
  return Array.from(map.values()).sort((a, b) => a.label.localeCompare(b.label))
}

// ── Grouping by owner (#2523, collections analysis §7 P0a) ─────────────────

export type PageGroupKind = "mine" | "crew" | "others" | "unowned" | "folder" | "unfiled"

export interface PageGroup {
  /** `mine`, `crew/<slug>`, `others`, `unowned`, `folder/<slug>` or `unfiled`
   *  — the collapse-state key. */
  key: string
  kind: PageGroupKind
  /** What the section header prints. */
  label: string
  /** Set on a crew group when the caller's reach says they belong to it. */
  member: boolean
  pages: PageView[]
  /** On a `folder` group: the folder itself, for its icon and colour. */
  folder?: PageFolderRef
  /**
   * On a `folder` group: how many of its pages the caller reaches, as the
   * SERVER counts them. Undefined when the folder is known only from a page
   * row, which happens while the folder list is still loading.
   */
  pageCount?: number
}

const CREW_PREFIX = "crew/"
const USER_PREFIX = "user/"

/**
 * The crews the caller belongs to, read off the pages' own `reach`: a
 * `crew:<slug>` entry is the server saying "you reach this through your
 * membership of <slug>". It is the only membership signal the list carries.
 * The crews list answers with a member COUNT and nothing about who, and a
 * roster call per crew is the second request this rail must not make. On a
 * server that sends no reach the set is empty and every crew sorts as
 * "other" — alphabetically, which is the honest order when nothing is known.
 */
export function crewMembershipFromReach(pages: readonly PageView[]): Set<string> {
  const crews = new Set<string>()
  for (const p of pages) {
    for (const r of p.reach ?? []) {
      if (r.startsWith("crew:")) {
        const slug = r.slice("crew:".length)
        if (slug) crews.add(slug)
      }
    }
  }
  return crews
}

/**
 * Mine, then the crews I belong to, then the other crews, then the personal
 * pages of other people, each A→Z inside its tier. Pages keep the order they
 * arrived in within a group. A group with nothing in it is not returned, so
 * a rail never draws an empty header.
 *
 * `membership` is read from EVERY page the caller can see, not from the
 * `pages` being grouped: the rail groups the filtered list, and a filter that
 * hides the one page carrying `crew:<slug>` must not demote the crew's other
 * pages — reached through a role — from "my crews" to "other crews". Pass the
 * unfiltered list, or the set already derived from it.
 */
export function groupPagesByOwner(
  pages: readonly PageView[],
  currentUserId: string | null | undefined,
  membership: readonly PageView[] | ReadonlySet<string> = pages,
): PageGroup[] {
  const me = currentUserId ? `${USER_PREFIX}${currentUserId}` : null
  const members = membership instanceof Set ? membership : crewMembershipFromReach(membership as readonly PageView[])

  const mine: PageView[] = []
  const others: PageView[] = []
  const unowned: PageView[] = []
  const crews = new Map<string, PageGroup>()

  for (const p of pages) {
    const ref = p.ownerRef
    if (!ref) {
      unowned.push(p)
    } else if (ref.startsWith(CREW_PREFIX)) {
      const slug = ref.slice(CREW_PREFIX.length)
      const cur = crews.get(ref)
      if (cur) cur.pages.push(p)
      else
        crews.set(ref, {
          key: ref,
          kind: "crew",
          label: p.ownerLabel ?? slug,
          member: members.has(slug),
          pages: [p],
        })
    } else if (me && ref === me) {
      mine.push(p)
    } else {
      others.push(p)
    }
  }

  const byLabel = (a: PageGroup, b: PageGroup) => a.label.localeCompare(b.label)
  const crewGroups = Array.from(crews.values())
  const out: PageGroup[] = []
  if (mine.length) out.push({ key: "mine", kind: "mine", label: "Mine", member: true, pages: mine })
  out.push(...crewGroups.filter((g) => g.member).sort(byLabel))
  out.push(...crewGroups.filter((g) => !g.member).sort(byLabel))
  if (others.length)
    out.push({ key: "others", kind: "others", label: "Owned by others", member: false, pages: others })
  if (unowned.length)
    out.push({ key: "unowned", kind: "unowned", label: "Unowned", member: false, pages: unowned })
  return out
}

// ── Grouping by folder (#2527, collections analysis §3 S-1) ────────────────

/** What the folder grouping needs to know about a folder the caller may read. */
export interface PageFolderLike extends PageFolderRef {
  pageCount: number
}

export const UNFILED_GROUP_KEY = "unfiled"

export function folderGroupKey(slug: string): string {
  return `folder/${slug}`
}

/** True when the server describes folders at all: every row carries the field,
 *  null or not. One row without it is an older server, and the rail must not
 *  draw a single "Unfiled" section over a list that was never filed. */
export function hasFolders(pages: readonly PageView[]): boolean {
  return pages.length > 0 && pages.every((p) => p.folder !== undefined)
}

/**
 * One group per folder, A→Z by name, then Unfiled last for the pages that
 * are in none. Every folder the caller may read is a group, INCLUDING one
 * with no page in it — those are the person's own folders, and a folder that
 * only appears once something is filed in it cannot be filed into. Unfiled is
 * drawn only when something is in it. A page whose folder is not in the
 * folder list (the list is still loading, or the two reads raced) still gets
 * its group, built from the reference on the row.
 */
export function groupPagesByFolder(
  pages: readonly PageView[],
  folders: readonly PageFolderLike[],
): PageGroup[] {
  const groups = new Map<string, PageGroup>()
  for (const f of folders) {
    groups.set(f.slug, {
      key: folderGroupKey(f.slug),
      kind: "folder",
      label: f.name,
      member: false,
      pages: [],
      folder: { slug: f.slug, name: f.name, icon: f.icon, color: f.color },
      pageCount: f.pageCount,
    })
  }
  const unfiled: PageView[] = []
  for (const p of pages) {
    const ref = p.folder ?? null
    if (!ref) {
      unfiled.push(p)
      continue
    }
    const cur = groups.get(ref.slug)
    if (cur) cur.pages.push(p)
    else
      groups.set(ref.slug, {
        key: folderGroupKey(ref.slug),
        kind: "folder",
        label: ref.name,
        member: false,
        pages: [p],
        folder: ref,
      })
  }
  const out = Array.from(groups.values()).sort((a, b) => a.label.localeCompare(b.label))
  if (unfiled.length)
    out.push({ key: UNFILED_GROUP_KEY, kind: "unfiled", label: "Unfiled", member: false, pages: unfiled })
  return out
}

// ── Query keys ─────────────────────────────────────────────────────────────

/**
 * The server's catalog filters (#4444): archived and test-made Pages are left
 * out of the list unless asked for. Omitted means the server default, exclude.
 */
export interface PageCatalogFilter {
  archived?: "include" | "only"
  testItems?: "include" | "only"
}
function catalogParams(catalog?: PageCatalogFilter): [string, string][] {
  return [
    ...(catalog?.archived ? [["archived", catalog.archived] as [string, string]] : []),
    ...(catalog?.testItems ? [["test_items", catalog.testItems] as [string, string]] : []),
  ]
}

/** `[resource, workspaceId, params?]` — CONTRIBUTING.md. */
export const pagesKeys = {
  /** Everything for one workspace; the invalidation scope. */
  all: (workspaceId: string) => ["pages", workspaceId] as const,
  // Omitting the human retains the existing invalidation prefix; reads always
  // append their authenticated human so private metadata cannot cross sessions.
  list: (workspaceId: string, humanId?: string, audience?: "personal", catalog?: PageCatalogFilter) => ["pages", workspaceId, { view: "list" }, ...(humanId === undefined ? [] : [humanId]), ...(audience ? [{ audience }] : []), ...(catalogParams(catalog).length ? [Object.fromEntries(catalogParams(catalog))] : [])] as const,
  detail: (workspaceId: string, slug: string, humanId?: string) => ["pages", workspaceId, { slug }, ...(humanId === undefined ? [] : [humanId])] as const,
}

// ── Hooks ──────────────────────────────────────────────────────────────────

/**
 * §10b.5b: every page is live. One websocket already exists, so an open page
 * is one more subscription on it and the broadcast carries no payload — we
 * re-read through the authorised path, which is why there is only ever one
 * copy of the per-panel permission filter.
 *
 * `realtime.reconnected` is the gap: a socket that dropped and came back
 * missed every push in between, and this surface has no poll backstop.
 *
 * That last clause is also why this returns the channel it registered: with no
 * poll backstop, "the socket is down" is not a cosmetic detail — it is the
 * difference between numbers that are current and numbers that stopped moving
 * without saying so. The header indicator is fed from here rather than from a
 * timer of its own, so it can never be lit on a page nothing is arriving at
 * (`components/features/pages/live-indicator.tsx`).
 */
function usePagesRealtime(
  workspaceId: string | null | undefined,
  pageId?: string | null,
): string | null {
  const qc = useQueryClient()
  const invalidate = useCallback(() => {
    if (!workspaceId) return
    qc.invalidateQueries({ queryKey: pagesKeys.all(workspaceId) })
  }, [qc, workspaceId])

  const channel = pageId ? `page:${pageId}` : null

  useRealtimeEventSafe("page.panel.updated", invalidate)
  useRealtimeEventSafe("realtime.reconnected", invalidate)
  useRealtimeChannelSafe(channel)
  return channel
}

/** An HTTP failure that keeps its status, so a 404 can get its own empty state. */
export class PagesRequestError extends Error {
  readonly status: number
  constructor(status: number, message: string) {
    super(message)
    this.name = "PagesRequestError"
    this.status = status
  }
}

function usePagesHumanIdentity() {
  const session = useSessionSafe()
  const humanId = session.status === "authenticated" ? session.data?.user.id ?? null : null
  const current = useRef(humanId)
  current.current = humanId
  return { humanId, current }
}

/** The page is not this person's to read, or is gone: what was read before no longer counts. */
const PAGE_REFUSED = [401, 403, 404, 410]

async function fetchJSON(url: string, signal: AbortSignal | undefined, what: string, onDenied: () => void, onHeaders?: (headers: Headers) => void) {
  const res = await apiFetch(url, { signal })
  if (!res.ok) {
    // An explicit refusal invalidates earlier private metadata. Merely masking
    // the current error would reveal it again if the next refresh returns 503.
    if (PAGE_REFUSED.includes(res.status)) onDenied()
    const body = await res.json().catch(() => null)
    const detail =
      body && typeof body === "object" && typeof (body as { error?: string }).error === "string"
        ? (body as { error: string }).error
        : null
    throw new PagesRequestError(res.status, detail ?? `${what}: ${res.status}`)
  }
  onHeaders?.(res.headers)
  return res.json()
}

export interface PageCatalogWindow {
  pages: PageView[]
  /** `X-Total-Count`: authorized rows matching every filter, before the window. */
  total: number
  loading: boolean
  error: string | null
}

/**
 * One server-filtered window of the index (#4471). `params` carries the
 * catalog filters and sort; null leaves the hook idle and sends nothing. The
 * key sits under `pagesKeys.all`, so realtime pushes and refreshes re-read it.
 */
export function usePageCatalogWindow(workspaceId: string | null | undefined, params: URLSearchParams | null, offset: number, limit: number): PageCatalogWindow {
  const qc = useQueryClient()
  const { humanId, current } = usePagesHumanIdentity()
  const search = params?.toString() ?? ""
  const queryKey = [...pagesKeys.all(workspaceId ?? ""), { view: "window" }, humanId ?? "", search, offset, limit] as const
  const query = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      if (!humanId || current.current !== humanId) throw new PagesRequestError(401, "Current human required.")
      const request = new URLSearchParams(search)
      request.set("workspace_id", workspaceId!)
      request.set("limit", String(limit))
      request.set("offset", String(offset))
      let total = 0
      const body = await fetchJSON(`/api/v1/pages?${request.toString()}`, signal, "pages", () => qc.setQueryData(queryKey, { rows: [], total: 0 }),
        headers => { total = Math.max(0, Number.parseInt(headers.get("X-Total-Count") ?? "", 10) || 0) })
      return { rows: bareOrKeyedListAnswer<WirePage>(body, "pages", "pages", "rows", "items", "data"), total }
    },
    enabled: Boolean(workspaceId && humanId && params),
    gcTime: 0,
    retry: false,
  })
  const denied = !humanId || query.error instanceof PagesRequestError && PAGE_REFUSED.includes(query.error.status)
  const pages = useMemo(() => (denied ? [] : query.data?.rows ?? []).map(toPageView), [query.data, denied])
  return {
    pages,
    total: denied ? 0 : query.data?.total ?? 0,
    loading: Boolean(params) && query.isPending && Boolean(workspaceId),
    error: query.error ? (query.error as Error).message : null,
  }
}

export interface UsePagesResult {
  pages: PageView[]
  loading: boolean
  error: string | null
  refresh: () => void
}

/**
 * The index. Route is workspace-unscoped (§11b.1) with `workspace_id` on the
 * query string, the same way the CLI appends it and the same way `/api/v1/inbox`
 * is called from this app.
 */
export function usePages(workspaceId: string | null | undefined, audience?: "personal", catalog?: PageCatalogFilter): UsePagesResult {
  const qc = useQueryClient()
  const { humanId, current } = usePagesHumanIdentity()
  const queryKey = pagesKeys.list(workspaceId ?? "", humanId ?? "", audience, catalog)
  const query = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      if (!humanId || current.current !== humanId) throw new PagesRequestError(401, "Current human required.")
      const params = new URLSearchParams({ workspace_id: workspaceId! })
      if (audience) params.set("audience", audience)
      for (const [key, value] of catalogParams(catalog)) params.set(key, value)
      const body = await fetchJSON(`/api/v1/pages?${params.toString()}`, signal, "pages", () => qc.setQueryData(queryKey, []))
      return bareOrKeyedListAnswer<WirePage>(body, "pages", "pages", "rows", "items", "data")
    },
    enabled: Boolean(workspaceId && humanId),
    gcTime: 0,
    retry: false,
  })

  usePagesRealtime(workspaceId)

  const denied = !humanId || query.error instanceof PagesRequestError && PAGE_REFUSED.includes(query.error.status)
  const pages = useMemo(() => (denied ? [] : query.data ?? []).map(toPageView), [query.data,denied])

  return {
    pages,
    loading: query.isPending && Boolean(workspaceId),
    error: query.error ? (query.error as Error).message : null,
    refresh: () => {
      if (workspaceId) qc.invalidateQueries({ queryKey: pagesKeys.all(workspaceId) })
    },
  }
}

export interface UsePageResult {
  refetch: () => void
  page: PageView | null
  /**
   * The record exactly as it came off the wire.
   *
   * `PageView` is the shape the RENDERER wants — states counted, provenance
   * flattened, spans defaulted — and it is lossy on purpose. The editor needs
   * the other thing: the document as stored, including the fields nothing
   * draws (`public`) and the placeholders it must not silently drop
   * (`sealed`). Deriving an edit from the rendered view is how a save deletes
   * a field nobody touched.
   */
  raw: WirePage | null
  loading: boolean
  error: string | null
  /** An explicit authorization or missing-resource refusal, unlike a transient metadata failure. */
  accessDenied: boolean
  /** True for a 404 — a slug that names nothing gets its own empty state. */
  notFound: boolean
  /**
   * Whether this page is actually receiving. Derived from the socket status
   * and the `page:{pageId}` registration above — never from a timer, and never
   * from "a payload arrived recently", which is a claim about the past.
   */
  live: PageLiveness
}

/** One page, with its panels and their payloads. */
export function usePage(
  workspaceId: string | null | undefined,
  slug: string | null | undefined,
): UsePageResult {
  const qc = useQueryClient()
  const { humanId, current } = usePagesHumanIdentity()
  const queryKey = pagesKeys.detail(workspaceId ?? "", slug ?? "", humanId ?? "")
  const query = useQuery<WirePage | null>({
    queryKey,
    queryFn: async ({ signal }) => {
      if (!humanId || current.current !== humanId) throw new PagesRequestError(401, "Current human required.")
      const params = new URLSearchParams({ workspace_id: workspaceId! })
      const body = await fetchJSON(
        `/api/v1/pages/${encodeURIComponent(slug!)}?${params.toString()}`,
        signal,
        "page",
        () => qc.setQueryData(queryKey, null),
      )
      return normalizePage(body)
    },
    enabled: Boolean(workspaceId && slug && humanId),
    gcTime: 0,
    retry: false,
  })

  const err = query.error as Error | null
  const denied = !humanId || err instanceof PagesRequestError && PAGE_REFUSED.includes(err.status)
  const raw = denied ? null : query.data ?? null
  const page = useMemo(() => (raw ? toPageView(raw) : null), [raw])
  const channel = usePagesRealtime(workspaceId, page?.id ?? null)
  const status = useRealtimeStatusSafe()

  return {
    page,
    raw,
    loading: query.isPending && Boolean(workspaceId) && Boolean(slug),
    error: err ? err.message : null,
    refetch: query.refetch,
    accessDenied: err instanceof PagesRequestError && PAGE_REFUSED.includes(err.status),
    notFound: err instanceof PagesRequestError && err.status === 404,
    live: pageLiveness(status, channel),
  }
}
