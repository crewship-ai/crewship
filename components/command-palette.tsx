"use client"

import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react"
import dynamic from "next/dynamic"
import { useGuardedRouter as useRouter } from "@/hooks/use-navigation-guard"
import {
  Network, Zap, Key, Activity, Settings, LayoutDashboard, Plus, ShieldCheck,
  CircleDot, Inbox, CalendarClock, Plug, History, MessageSquare,
  LayoutTemplate, Target, Timer, ArrowLeftRight,
} from "lucide-react"
import { StatusIcon } from "@/components/features/issues/status-icon"
import { PriorityIcon } from "@/components/features/issues/priority-icon"
import { visibleSettingsSections } from "@/components/features/settings/settings-nav"
import { entityHref } from "@/lib/entity-links"
import { paletteFilter } from "@/lib/palette-filter"
import { paletteDestinations, type PaletteDestination } from "@/lib/palette-destinations"
import { routineHref } from "@/lib/routine-href"
import { emitChatEvent } from "@/lib/telemetry"
import {
  CONVERSATION_SEARCH_DEBOUNCE_MS,
  CONVERSATION_SEARCH_MIN_QUERY,
  conversationHitHref,
  conversationHitSnippet,
  searchConversations,
  type ConversationHit,
} from "@/lib/conversation-search"
import { formatRelativeShort } from "@/lib/time"
import { useAbilities } from "@/hooks/use-abilities"
import { useIsInstanceAdmin, useSessionSafe } from "@/hooks/use-auth"
import { normalizePageList, toPageView, type PageView } from "@/hooks/use-pages"
import { PageGlyph } from "@/components/features/pages/page-glyph"
import { UserAvatar } from "@/components/ui/user-avatar"
import {
  CommandDialog,
  CommandInput,
  CommandList,
  CommandEmpty,
  CommandGroup,
  CommandItem,
} from "@/components/ui/command"
import { useWorkspace } from "@/hooks/use-workspace"
import { useTrustedWorkspaceId } from "@/hooks/use-access-mode"
import { getCrewDotColor } from "@/lib/entities"
import { apiFetch } from "@/lib/api-fetch"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { CrewIcon } from "@/components/ui/crew-icon"
import { cn } from "@/lib/utils"

interface AgentResult {
  id: string
  name: string
  slug: string
  role_title: string | null
  status: string
  avatar_seed: string | null
  avatar_style: string | null
  /** Stored avatar render (#1297); null means generate from the seed. */
  avatar_url?: string | null
  crew: { name: string; slug: string; color: string | null; avatar_style?: string | null } | null
}

interface CrewResult {
  id: string
  name: string
  slug: string
  color: string | null
  icon: string | null
  _count: { agents: number; members: number }
}

interface SkillResult {
  id: string
  name: string
  slug: string
  display_name: string | null
  category: string
}

interface CredentialResult {
  id: string
  name: string
  provider: string
  type: string
}

interface IssueResult {
  id: string
  identifier: string | null
  title: string
  status: string
  priority: string
  assignee_name: string | null
  crew_name: string | null
  crew_slug: string | null
}

interface ProjectResult {
  id: string
  name: string
  slug: string
  color: string
  /** Named glyph, same vocabulary crews use. Null = the folder default. */
  icon: string | null
  status: string
  issue_count: number
}

interface RoutineResult {
  id: string
  slug: string
  name: string
  description: string
  status: string
}

interface MemberResult {
  id: string
  role: string
  user: { id: string; email: string; full_name: string | null; avatar_url: string | null }
}

interface IntegrationResult {
  id: string
  name: string
  display_name: string
  transport: string
  icon: string | null
  crew_name?: string
  enabled: boolean
}

interface MissionResult {
  id: string
  title: string
  status: string
  lead_agent_name?: string
}

interface ScheduleResult {
  id: string
  name: string
  target_pipeline_slug?: string
  cron_expr?: string
}

interface AutomationResult {
  id: string
  name: string
  enabled: boolean
  event_type?: string
  action?: { routine_slug?: string }
}

/** A crew's own MCP server (GET /integrations/crews) — the rows /integrations can open one by one. */
interface CrewToolResult {
  id: string
  name: string
  display_name: string
  transport: string
  icon: string | null
  crew_name: string
}

/** A list body as an array of objects carrying `fields`, or []. Bodies that are an envelope name it. */
function rowsOf<T>(body: unknown, envelope: string | null, fields: string[]): T[] {
  const list = envelope && body && typeof body === "object" && !Array.isArray(body)
    ? (body as Record<string, unknown>)[envelope]
    : body
  if (!Array.isArray(list)) return []
  return list.filter(
    (r): r is T => !!r && typeof r === "object" && fields.every((f) => typeof (r as Record<string, unknown>)[f] === "string"),
  )
}

/** The plan view of a routine, where its schedules, webhooks and automations live. */
function routinePlanHref(slug: string, scheduleId?: string): string {
  return `/routines?slug=${encodeURIComponent(slug)}&view=plan${scheduleId ? `#schedule-${encodeURIComponent(scheduleId)}` : ""}`
}

/**
 * A page row as the palette draws it: the shared view every Pages surface
 * consumes, plus the one index flag `toPageView` does not carry. The list is
 * the same RBAC-filtered index /pages renders (pages_handler.go List), so a
 * row is here because the caller reaches the page — a Pages App and a page
 * with only a project draft are ordinary rows, exactly as on the overview.
 */
interface PageResult {
  view: PageView
  hasApplication: boolean
}

/**
 * The rows of a list body, or null when the body is not a list at all — a
 * bare array or one of the envelopes `normalizePageList` reads. The
 * distinction matters here and nowhere else: an empty list is a verified
 * answer ("you reach no page"), an unrecognised body is no answer, and only
 * the first may certify a Recent row.
 */
function toPageResults(body: unknown): PageResult[] | null {
  const isList =
    Array.isArray(body) ||
    (!!body && typeof body === "object" &&
      ["pages", "rows", "items", "data"].some((k) => Array.isArray((body as Record<string, unknown>)[k])))
  if (!isList) return null
  return normalizePageList(body)
    .filter((raw) => !!raw && typeof raw === "object")
    .map((raw) => ({ view: toPageView(raw), hasApplication: raw.has_application === true }))
    .filter((p) => p.view.slug !== "")
}

/**
 * `/artifacts?item=<slug>` for a saved item: the Artifacts library opens it
 * and moves to its immutable ID address. Pages is never a destination
 * (owner, 8 Nov 2026).
 */
function pageHref(slug: string): string {
  return `/artifacts?${new URLSearchParams({ item: slug })}`
}

/**
 * The slug a Recent row points at, or null when the row is not an item deep
 * link: `/artifacts?item=<slug>`, or `/pages/<slug>` (a `?tab=` included)
 * saved before Artifacts was the only home. The `/artifacts` and old `/pages`
 * index rows are not items and are not checked.
 */
function pageSlugOfHref(href: string): string | null {
  if (/^\/artifacts(?:[?#]|$)/.test(href)) {
    const query = href.split("#")[0].split("?")[1]
    return query === undefined ? null : new URLSearchParams(query).get("item")
  }
  const m = /^\/pages\/([^/?#]+)/.exec(href)
  if (!m) return null
  try {
    return decodeURIComponent(m[1])
  } catch {
    return null
  }
}

/** A Recent row saved before Artifacts was the only home: the old Pages index is the library now. */
function currentEntry<T extends { href: string; label: string }>(entry: T): T {
  return /^\/pages(?:[?#]|$)/.test(entry.href) ? { ...entry, href: "/artifacts", label: "Artifacts" } : entry
}

const PROVIDER_LABELS: Record<string, string> = {
  ANTHROPIC: "Anthropic",
  OPENAI: "OpenAI",
  GOOGLE: "Google",
  CURSOR: "Cursor",
  FACTORY: "Factory",
  NONE: "Custom",
}

// Every destination the sidebar offers, plus the few surfaces that have a
// page but no sidebar row. "Agents" is deliberately absent: /crews/agents was
// deleted by the crews redesign, agents live in the /crews canvas, and typing
// "agents" reaches the Crews row by keyword and the agents themselves by name.
const NAV_ITEMS: Array<{ title: string; href: string; icon: typeof Network; keywords: string[] }> = [
  { title: "Dashboard", href: "/", icon: LayoutDashboard, keywords: [] },
  { title: "Issues", href: "/issues", icon: CircleDot, keywords: [] },
  { title: "Crews", href: "/crews", icon: Network, keywords: ["agents", "roster", "canvas"] },
  { title: "Inbox", href: "/inbox", icon: Inbox, keywords: [] },
  // The Journal is Activity now (F-02): typing "journal" lands here.
  { title: "Activity", href: "/activity", icon: Activity, keywords: ["runs", "traces", "journal", "audit"] },
  { title: "Routines", href: "/routines", icon: CalendarClock, keywords: ["pipelines"] },
  { title: "Artifacts", href: "/artifacts", icon: LayoutTemplate, keywords: ["pages", "dashboards", "panels"] },
  { title: "Integrations", href: "/integrations", icon: Plug, keywords: ["mcp", "notifications", "channels"] },
  { title: "Skills", href: "/skills", icon: Zap, keywords: [] },
  { title: "Credentials", href: "/credentials", icon: Key, keywords: ["secrets", "tokens"] },
  { title: "Runs", href: "/activity?what=work", icon: Activity, keywords: [] },
  { title: "Settings", href: "/settings", icon: Settings, keywords: [] },
  { title: "Admin", href: "/admin", icon: ShieldCheck, keywords: [] },
]

// Creating a crew or an agent is a DIALOG on /crews, not a route — the
// redesign deleted /crews/new and /crews/agents/new, and the palette went on
// pointing at both, so its two most prominent rows landed on an empty page
// carrying nothing but the sidebar. The `?new=` param opens the same dialog
// the crews sub-bar does.
//
// Gated on CASL, which starts both at MANAGER. A VIEWER offered "Create new
// agent" is being told to try something the server will refuse.
const QUICK_ACTIONS = [
  { title: "Create new agent", href: "/crews?new=agent", icon: Plus, subject: "Agent", keywords: ["add", "new", "agent"] },
  { title: "Create new crew", href: "/crews?new=crew", icon: Plus, subject: "Crew", keywords: ["add", "new", "crew", "team"] },
] as const

// The issue list is fetched whole and filtered in the browser — there is no
// server-side search route. 50 was a page size masquerading as a search: the
// 51st issue simply did not exist as far as ⌘K was concerned, and the palette
// answered "No results found", which was not true.
//
// 100 is the SERVER's ceiling, not a preference: issue_handler_crud.go clamps
// anything above it back down to 50, so asking for more than this is asking
// for less. (An earlier version of this asked for 500 and kept the very
// behaviour it meant to fix.) Past the ceiling the list really is truncated,
// and the palette says so rather than implying it searched everything.
const ISSUE_FETCH_LIMIT = 100

interface CommandPaletteProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** Text typed in when it opens: the not-found page's missing path (CHR-03). */
  initialQuery?: string
}

// =============================================================================
// The search bar's panel, drawn from the top bar's popover kit.
//
// ⌘K is the fourth surface in that strip and was the one that looked least
// like the other three: a centred dialog with 12px muted group labels, 12px
// rows on 6px padding, no frame in common with the Inbox popover it sits two
// icons away from. It carries the same kind of content — grouped rows of
// things you can open — so it now carries the same chrome:
//
//   frame    — the popover's border/card/shadow, dropped from the top of the
//              viewport rather than centred, so it reads as coming out of the
//              search field it was opened from.
//   heading  — the kit's section header: uppercase, tracked, on the subtle
//              fill, with the group's own name.
//   row      — the kit's row: identity on the left, what it IS in the middle,
//              what it is ABOUT on the right.
//   footer   — the kit's action strip, here carrying the keys.
//
// The classes below are the arbitrary-variant form of the same values in
// components/layout/bar-menu.tsx, because cmdk owns the elements they land on
// and the kit's components cannot be substituted for them.
// =============================================================================

const PALETTE_COMMAND_CLASS = [
  "[&_[data-slot=command-input-wrapper]]:h-11",
  "[&_[data-slot=command-input-wrapper]]:border-foreground/[0.06]",
  "[&_[data-slot=command-input-wrapper]]:px-3",
  "[&_[cmdk-item]_svg]:h-4 [&_[cmdk-item]_svg]:w-4",
].join(" ")

// The kit's BarMenuSection header. Layout lands on cmdk's heading element;
// the type role rides on the ReactNode passed as `heading` (below), because a
// class from @layer utilities cannot be used inside an arbitrary variant.
const PALETTE_GROUP_CLASS = [
  "p-0",
  "[&_[cmdk-group-heading]]:flex [&_[cmdk-group-heading]]:items-center",
  "[&_[cmdk-group-heading]]:border-b [&_[cmdk-group-heading]]:border-foreground/[0.04]",
  "[&_[cmdk-group-heading]]:bg-surface-subtle/60",
  "[&_[cmdk-group-heading]]:px-3 [&_[cmdk-group-heading]]:py-1",
  "[&_[cmdk-group-heading]]:font-normal",
].join(" ")

// The kit's BarMenuRow: same padding, same gap, same hover fill.
// Every row registers "<its own name> … <kind>", never "<kind> <name>".
//
// cmdk matches on this string, and paletteFilter ranks a value that STARTS
// with the query above one that merely contains it. Leading with the kind put
// six characters in front of every real name, so "ops" scored the crew called
// Ops exactly as highly as an issue that happens to mention it, and the group
// that rendered first won. The kind still trails so that typing "crew" or
// "routine" lists them all.
const PALETTE_ITEM_CLASS =
  "gap-2.5 rounded-none px-3 py-2 data-[selected=true]:bg-foreground/[0.04] data-[selected=true]:text-foreground"

// ── Recent ─────────────────────────────────────────────────────────────────
//
// The palette had no memory: every open showed the same alphabet, so it was a
// tool for when you did not know where something was, rather than one you
// reach for constantly. The last few things you opened, newest first, at the
// top.
//
// Local to the browser on purpose — this is a UI convenience, not workspace
// state, and shipping it to the server would mean a table, a migration and a
// sync story for something a user would not miss on a new machine.

// Scoped to the person AND the workspace: one shared browser profile, a
// workspace switch or a different login must not be offered the previous
// identity's rows. History written under the old unscoped key is dropped
// once rather than migrated — there is no telling whose it was.
const LEGACY_RECENT_KEY = "crewship.palette.recent"
const RECENT_KEY_PREFIX = "crewship.palette.recent:"
const RECENT_MAX = 5

interface RecentEntry {
  href: string
  label: string
  group: string
}

/** The storage key for one identity, or null when there is no identity to key on. */
function recentKeyFor(userId: string | null, workspaceId: string | null | undefined): string | null {
  if (!userId || !workspaceId) return null
  return `${RECENT_KEY_PREFIX}${userId}:${workspaceId}`
}

function dropLegacyRecent() {
  if (typeof window === "undefined") return
  try {
    window.localStorage.removeItem(LEGACY_RECENT_KEY)
  } catch {
    // Nothing to do: a store that cannot be written cannot hold the old key either.
  }
}

function readRecent(key: string | null): RecentEntry[] {
  if (typeof window === "undefined" || !key) return []
  try {
    const raw = window.localStorage.getItem(key)
    if (!raw) return []
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed)) return []
    // Trust nothing from storage: another tab, an older build or a user with
    // devtools can all have written something else here, and a palette that
    // throws on open is worse than one with no history.
    return parsed
      .filter(
        (e): e is RecentEntry =>
          !!e && typeof e === "object" &&
          typeof (e as RecentEntry).href === "string" &&
          typeof (e as RecentEntry).label === "string" &&
          typeof (e as RecentEntry).group === "string",
      )
      .slice(0, RECENT_MAX)
  } catch {
    return []
  }
}

function pushRecent(key: string | null, entry: RecentEntry) {
  if (typeof window === "undefined" || !key) return
  try {
    const next = [entry, ...readRecent(key).filter((e) => e.href !== entry.href)].slice(0, RECENT_MAX)
    window.localStorage.setItem(key, JSON.stringify(next))
  } catch {
    // A full or blocked store costs the history, never the navigation.
  }
}

// The brand marks load with the first row that draws one, never with the page
// (components/command-palette-brands.tsx). Until then the row keeps the mark's
// space; if they cannot load, it wears the generic glyph of its kind.
const loadBrands = () => import("@/components/command-palette-brands").catch(() => ({
  CredentialBrand: () => <Key className="h-4 w-4 shrink-0 text-muted-foreground" />,
  IntegrationBrand: () => <Plug className="h-4 w-4 shrink-0 text-muted-foreground" />,
}))
const brandSpace = () => <span className="h-4 w-4 shrink-0" aria-hidden />
const CredentialBrand = dynamic<{ provider: string }>(() => loadBrands().then((m) => m.CredentialBrand), { loading: brandSpace })
const IntegrationBrand = dynamic<{ name: string; transport: string }>(() => loadBrands().then((m) => m.IntegrationBrand), { loading: brandSpace })

/** Group label, in the kit's section-header type role. */
function GroupLabel({ children }: { children: React.ReactNode }) {
  return <span className="type-meta uppercase tracking-wider text-foreground/40">{children}</span>
}

export function CommandPalette({ open, onOpenChange, initialQuery }: CommandPaletteProps) {
  const router = useRouter()
  const { workspaceId, role, workspaces, setWorkspaceId } = useWorkspace()
  // The lists below are not on the restricted allowlist; a restricted (or
  // not-yet-known) session gets the static rows only.
  const listWorkspaceId = useTrustedWorkspaceId()
  const { abilities } = useAbilities()
  // Who is looking, for the Recent key only. The lists need no gate on it:
  // every fetch is RBAC-filtered server-side against the session cookie.
  const { data: session, status: authStatus } = useSessionSafe()
  const userId = session?.user.id ?? null
  const recentKey = recentKeyFor(userId, workspaceId)
  // The Admin console is ADMIN+ (#865); the sidebar/toolbar already filter it,
  // so the palette must too — otherwise a MEMBER sees an "Admin" command that
  // just bounces them off /admin.
  // Admin is the instance console: shown to instance administrators only.
  const isAdmin = useIsInstanceAdmin() === true

  const [agents, setAgents] = useState<AgentResult[]>([])
  const [crews, setCrews] = useState<CrewResult[]>([])
  const [skills, setSkills] = useState<SkillResult[]>([])
  const [credentials, setCredentials] = useState<CredentialResult[]>([])
  const [issues, setIssues] = useState<IssueResult[]>([])
  const [projects, setProjects] = useState<ProjectResult[]>([])
  const [routines, setRoutines] = useState<RoutineResult[]>([])
  const [members, setMembers] = useState<MemberResult[]>([])
  const [integrations, setIntegrations] = useState<IntegrationResult[]>([])
  const [pages, setPages] = useState<PageResult[]>([])
  const [missions, setMissions] = useState<MissionResult[]>([])
  const [schedules, setSchedules] = useState<ScheduleResult[]>([])
  const [automations, setAutomations] = useState<AutomationResult[]>([])
  const [crewTools, setCrewTools] = useState<CrewToolResult[]>([])
  // Whether the Pages list of THIS open answered. A Recent row that names a
  // page is shown only against a list that did: while it is pending, or
  // after a 403/500/unreadable body, the row's stored name could be a page
  // the caller no longer reaches, and an old name on screen is a leak.
  const [pagesLoaded, setPagesLoaded] = useState(false)
  const [recent, setRecent] = useState<RecentEntry[]>([])
  // ── Conversations ───────────────────────────────────────────────────────
  //
  // The one group that cannot be fetched once and filtered in the browser:
  // messages are the largest thing in the workspace and the only one whose
  // match is a phrase rather than a name. So this group asks the server on
  // every (debounced) keystroke, while every other group stays exactly as it
  // was — the entity rows never wait on it, and a failed or unconfigured
  // search simply renders no group at all.
  const [query, setQuery] = useState(open ? initialQuery ?? "" : "")
  const [conversations, setConversations] = useState<ConversationHit[]>([])
  const filteredIssues = issues.filter((issue) => issue.identifier)
  // A full page means there are probably more behind it. Saying so beats
  // "No results found" for an issue that exists but was never fetched.
  const issuesTruncated = issues.length >= ISSUE_FETCH_LIMIT

  // The settings sections come from the settings nav itself, filtered by the
  // same predicate it uses, so the palette can never advertise a pane the
  // nav hides or the layout would bounce the caller out of.
  const settingsLinks = useMemo(() => visibleSettingsSections(role), [role])

  // Cards, tabs, sections and button-only actions inside the pages (#3045),
  // each behind the gate its page applies. They join only once something is
  // typed: an empty palette stays a short list of where you were and where
  // you can go, not every card in the product.
  const destinations = useMemo(() => paletteDestinations({ role, isInstanceAdmin: isAdmin }), [role, isAdmin])
  const typing = query.trim() !== ""
  const otherWorkspaces = (workspaces ?? []).filter((w) => w.id !== workspaceId)

  // CASL starts "create Crew" and "create Agent" at MANAGER. Offering either
  // to a MEMBER is telling them to try something the server refuses.
  const allowedQuickActions = useMemo(
    () => QUICK_ACTIONS.filter((a) => abilities.can("create", a.subject)),
    [abilities],
  )

  // Read once per open, not on every render: the list must not reshuffle
  // under the cursor while the palette is up. Re-read when the identity
  // changes under an open palette, so the rows are always that identity's.
  useEffect(() => {
    if (!open) return
    dropLegacyRecent()
    setRecent(readRecent(recentKey))
  }, [open, recentKey])

  // The crew names the index does not carry (it sends `owner_crew_slug`),
  // from the crews list already in hand — no second request.
  const crewNameBySlug = useMemo(() => {
    const m = new Map<string, string>()
    for (const c of crews) m.set(c.slug, c.name)
    return m
  }, [crews])

  // What a page row says on the right: the folder it is filed in, else the
  // crew that owns it. Both come from lists the caller is already allowed
  // to see, so the label can never say more than the index does.
  const pageContextOf = (p: PageResult): string | null => {
    if (p.view.folder) return p.view.folder.name
    const ref = p.view.ownerRef
    if (ref?.startsWith("crew/")) {
      const slug = ref.slice("crew/".length)
      return crewNameBySlug.get(slug) ?? slug
    }
    return null
  }

  // Recent, with every page row checked against the authorised list this
  // open fetched — by slug, no per-row request. A page that was deleted or
  // whose access was revoked is simply not in the list, and its row goes
  // with it; a verified row wears the page's CURRENT name, not the one it
  // was opened under. Nothing else in Recent is affected.
  const recentRows = useMemo(() => {
    const bySlug = new Map(pages.map((p) => [p.view.slug, p]))
    const rows: RecentEntry[] = []
    for (const entry of recent) {
      const slug = pageSlugOfHref(entry.href)
      if (slug === null) {
        rows.push(currentEntry(entry))
        continue
      }
      if (!pagesLoaded) continue
      const page = bySlug.get(slug)
      if (!page) continue
      // An old /pages row opens at the item's Artifacts address now.
      rows.push({ ...entry, href: pageHref(slug), label: page.view.name, group: "Artifacts" })
    }
    // An old and a new address of the same place collapse into one row.
    return rows.filter((row, index) => rows.findIndex((other) => other.href === row.href) === index)
  }, [recent, pages, pagesLoaded])

  // Focus goes back to where the person was. The dialog does that only for a
  // trigger of its own, and the palette opens from a key and several buttons.
  // Noted before the dialog takes focus (an effect of its own), returned after.
  const cameFrom = useRef<Element | null>(null)
  useLayoutEffect(() => { if (open) cameFrom.current = document.activeElement }, [open])
  useEffect(() => {
    if (open) return
    if (cameFrom.current instanceof HTMLElement) cameFrom.current.focus({ preventScroll: true })
    cameFrom.current = null
  }, [open])

  // A closed palette keeps no query: the next ⌘K opens on a clean field, and
  // the group it drew does not flash back before the first keystroke.
  useEffect(() => {
    if (!open) {
      setQuery("")
      setConversations([])
    }
  }, [open])

  // Opened with text already typed (the not-found page's missing path).
  useEffect(() => {
    if (open && initialQuery) setQuery(initialQuery)
  }, [open, initialQuery])

  // Debounced, cancellable conversation search. The abort does two jobs:
  // it stops the in-flight request when a newer keystroke replaces it, and
  // it drops a late response that would otherwise overwrite fresher rows.
  useEffect(() => {
    if (!open || !listWorkspaceId) return
    const trimmed = query.trim()
    if (trimmed.length < CONVERSATION_SEARCH_MIN_QUERY) {
      setConversations([])
      return
    }
    const ac = new AbortController()
    const timer = setTimeout(() => {
      void searchConversations(trimmed, { workspaceId: listWorkspaceId, signal: ac.signal }).then((hits) => {
        if (ac.signal.aborted) return
        setConversations(hits)
        // One event per request that actually ran, so the count is searches
        // and not keystrokes. The terms are not recorded — what somebody types
        // into ⌘K is as private as the message they are hunting for — and a
        // search returning nothing is the most informative row in the table.
        emitChatEvent("conversation_search_run", {
          result_count: hits.length,
          has_results: hits.length > 0,
          source: "palette",
        })
      })
    }, CONVERSATION_SEARCH_DEBOUNCE_MS)
    return () => {
      clearTimeout(timer)
      ac.abort()
    }
  }, [open, listWorkspaceId, query])

  // Only hits that can actually be opened. A hit whose agent slug did not
  // resolve has nowhere to navigate, and a row that goes nowhere is worse
  // than one that is absent.
  const conversationRows = useMemo(
    () =>
      conversations
        .map((hit) => ({ hit, href: conversationHitHref(hit) }))
        .filter((row): row is { hit: ConversationHit; href: string } => row.href !== null),
    [conversations],
  )

  useEffect(() => {
    // Cleared FIRST, on every run: a workspace that changed or went away and
    // a user who signed out both leave the previous identity's rows on
    // screen otherwise, and the abort below only stops the LATE answer from
    // bringing them back. The `!workspaceId` branch used to skip this.
    setAgents([])
    setCrews([])
    setSkills([])
    setCredentials([])
    setIssues([])
    setProjects([])
    setRoutines([])
    setMembers([])
    setIntegrations([])
    setPages([])
    setMissions([])
    setSchedules([])
    setAutomations([])
    setCrewTools([])
    setPagesLoaded(false)
    if (!open || !listWorkspaceId || authStatus === "unauthenticated") return
    const ac = new AbortController()
    const qs = `workspace_id=${listWorkspaceId}`
    const ws = encodeURIComponent(listWorkspaceId)

    const opts = { signal: ac.signal }
    // Every list is RBAC-filtered server-side, so what comes back is already
    // what this caller may see. Only the STATIC rows above need a gate.
    Promise.allSettled([
      apiFetch(`/api/v1/agents?${qs}`, opts),
      apiFetch(`/api/v1/crews?${qs}`, opts),
      apiFetch(`/api/v1/skills?${qs}`, opts),
      apiFetch(`/api/v1/credentials?${qs}`, opts),
      apiFetch(`/api/v1/issues?${qs}&limit=${ISSUE_FETCH_LIMIT}`, opts),
      apiFetch(`/api/v1/projects?${qs}`, opts),
      apiFetch(`/api/v1/workspaces/${ws}/pipelines`, opts),
      apiFetch(`/api/v1/workspaces/${ws}/members`, opts),
      apiFetch(`/api/v1/integrations?${qs}`, opts),
      // No `limit`: the page index is unpaginated and complete by contract
      // (the instance page limit, 100 by default, caps a workspace), so the palette
      // searches every page the caller reaches. Metadata only — no panel
      // payloads, no application source.
      apiFetch(`/api/v1/pages?${qs}`, opts),
      // 200 is the server's ceiling for the workspace mission list.
      apiFetch(`/api/v1/missions?${qs}&limit=200`, opts),
      apiFetch(`/api/v1/workspaces/${ws}/pipeline-schedules`, opts),
      apiFetch(`/api/v1/automations?${qs}`, opts),
      apiFetch(`/api/v1/integrations/crews?${qs}`, opts),
    ]).then(async (settled) => {
      if (ac.signal.aborted) return
      // A body that is not JSON is a failed list, never a thrown palette.
      const safeJson = async (r: PromiseSettledResult<Response>) =>
        r.status === "fulfilled" && r.value.ok ? r.value.json().catch(() => null) : null
      const [agentsData, crewsData, skillsData, credsData, issuesData, projectsData, routinesData, membersData, integrationsData, pagesData, missionsData, schedulesData, automationsData, crewToolsData] =
        await Promise.all(settled.map(safeJson))
      if (ac.signal.aborted) return
      if (agentsData) setAgents(agentsData)
      if (crewsData) setCrews(crewsData)
      if (skillsData) setSkills(skillsData)
      if (credsData) setCredentials(credsData)
      if (issuesData) setIssues(issuesData)
      if (projectsData) setProjects(projectsData)
      if (routinesData) setRoutines(routinesData)
      if (membersData) setMembers(membersData)
      if (integrationsData) setIntegrations(integrationsData)
      setMissions(rowsOf<MissionResult>(missionsData, null, ["id", "title"]))
      setSchedules(rowsOf<ScheduleResult>(schedulesData, null, ["id", "name"]).filter((x) => x.target_pipeline_slug))
      setAutomations(rowsOf<AutomationResult>(automationsData, "automations", ["id", "name"]).filter((x) => x.action?.routine_slug))
      setCrewTools(rowsOf<CrewToolResult>(crewToolsData, null, ["id", "name", "crew_name"]))
      // A body the normaliser does not recognise yields no rows AND no
      // verified list: a malformed answer must not certify anyone's Recent.
      const pageRows = pagesData ? toPageResults(pagesData) : null
      if (pageRows) {
        setPages(pageRows)
        setPagesLoaded(true)
      }
    })

    return () => ac.abort()
  }, [open, listWorkspaceId, userId, authStatus])

  function runCommand(fn: () => void) {
    onOpenChange(false)
    fn()
  }

  /** Navigate, and remember it for the Recent section. */
  function go(href: string, label: string, group: string) {
    pushRecent(recentKey, { href, label, group })
    runCommand(() => router.push(href))
  }

  return (
    <CommandDialog
      open={open}
      onOpenChange={onOpenChange}
      title="Command Palette"
      description="Search agents, crews, skills, and more..."
      // Dropped from the top rather than centred: it belongs to the search
      // field in the bar, and the bar is where the eye already is.
      className="top-[12dvh] translate-y-0 gap-0 rounded-lg border-foreground/[0.1] bg-card p-0 shadow-xl sm:max-w-[600px]"
      commandClassName={PALETTE_COMMAND_CLASS}
      filter={paletteFilter}
      showCloseButton={false}
    >
      {/* Controlled, because one group (Conversations) searches the server
          with what was typed rather than filtering a list already in hand. */}
      <CommandInput
        placeholder="Search issues, agents, settings…"
        value={query}
        onValueChange={setQuery}
      />
      <CommandList className="max-h-[420px]">
        {/* cmdk counts only the rows IT filtered, and the conversation rows
            are force-mounted past that filter — so with hits on screen its
            "empty" state is a lie. Withhold it while they are showing. */}
        {conversationRows.length === 0 && (
          <CommandEmpty>
            <span className="type-row text-muted-foreground">No results found.</span>
          </CommandEmpty>
        )}

        {recentRows.length > 0 && (
          <CommandGroup heading={<GroupLabel>Recent</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {recentRows.map((entry) => (
              <CommandItem
                key={entry.href}
                value={`${entry.label} ${entry.group} recent`}
                className={PALETTE_ITEM_CLASS}
                data-href={entry.href}
                onSelect={() => go(entry.href, entry.label, entry.group)}
              >
                <History className="h-4 w-4 text-muted-foreground" />
                <span className="type-row flex-1 truncate">{entry.label}</span>
                <span className="type-meta text-muted-foreground-soft">{entry.group}</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {allowedQuickActions.length > 0 && (
          <CommandGroup heading={<GroupLabel>Quick actions</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {allowedQuickActions.map((action) => (
              <CommandItem
                key={action.href}
                value={action.title}
                keywords={[...action.keywords]}
                data-href={action.href}
                className={PALETTE_ITEM_CLASS}
                onSelect={() => go(action.href, action.title, "Quick actions")}
              >
                <action.icon className="h-4 w-4 text-muted-foreground" />
                <span className="type-row">{action.title}</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {typing && destinations.length > 0 && (
          <>
            <CommandGroup heading={<GroupLabel>Actions</GroupLabel>} className={PALETTE_GROUP_CLASS}>
              {destinations.filter((d) => d.kind === "action").map((d) => (
                <DestinationRow key={d.id} d={d} onSelect={() => go(d.href, d.title, d.trail)} />
              ))}
            </CommandGroup>
            {/* Cards, tabs and sections inside the pages. The trail says
                where each lives, so "Danger zone" reads as Settings › General
                rather than as a page of its own. */}
            <CommandGroup heading={<GroupLabel>Settings &amp; sections</GroupLabel>} className={PALETTE_GROUP_CLASS}>
              {destinations.filter((d) => d.kind === "place").map((d) => (
                <DestinationRow key={d.id} d={d} onSelect={() => go(d.href, d.title, d.trail)} />
              ))}
            </CommandGroup>
          </>
        )}

        {conversationRows.length > 0 && (
          // forceMount on both the group and its rows: these hits were
          // ranked by the server's BM25 over the whole message, and cmdk's
          // own filter — which only sees the 140-character preview — would
          // hide the very row the query found.
          <CommandGroup
            forceMount
            heading={<GroupLabel>Conversations</GroupLabel>}
            className={PALETTE_GROUP_CLASS}
          >
            {conversationRows.map(({ hit, href }, position) => {
              const snippet = conversationHitSnippet(hit)
              const who = hit.agent_name || hit.agent_slug || ""
              return (
                <CommandItem
                  key={hit.id}
                  forceMount
                  // The message id trails the label so two identical
                  // snippets from one agent stay two distinct rows — cmdk
                  // keys its selection state on this string.
                  value={`${snippet} ${who} conversation ${hit.id}`}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => {
                    // The RANK, not the row. A search whose answer is always
                    // opened at position 4 is a ranking bug, and nothing else
                    // in the product can see it.
                    emitChatEvent("conversation_search_result_opened", {
                      session_id: hit.session_id,
                      position,
                      result_count: conversationRows.length,
                      source: "palette",
                    })
                    go(href, snippet, "Conversations")
                  }}
                >
                  <MessageSquare className="h-4 w-4 shrink-0 text-muted-foreground" />
                  <span className="type-row flex-1 truncate">{snippet}</span>
                  <span className="type-meta max-w-[120px] truncate text-muted-foreground-soft">{who}</span>
                  <span className="type-meta shrink-0 text-muted-foreground-soft">{formatRelativeShort(hit.ts)}</span>
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {filteredIssues.length > 0 && (
          <CommandGroup heading={<GroupLabel>Issues</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {filteredIssues.map((issue) => (
              <CommandItem
                key={issue.id}
                value={`${issue.identifier} ${issue.title} issue`}
                keywords={[issue.status, issue.priority, issue.assignee_name ?? "", issue.crew_name ?? ""]}
                className={PALETTE_ITEM_CLASS}
                data-href={`/issues/${issue.identifier}`}
                onSelect={() => go(`/issues/${issue.identifier}`, issue.title, "Issues")}
              >
                <StatusIcon status={issue.status} className="h-4 w-4 shrink-0" />
                <span className="type-meta shrink-0 font-mono text-muted-foreground-soft">{issue.identifier}</span>
                <span className="type-row flex-1 truncate">{issue.title}</span>
                <PriorityIcon priority={issue.priority as "urgent" | "high" | "medium" | "low" | "none"} className="h-3.5 w-3.5 shrink-0" />
              </CommandItem>
            ))}
            {issuesTruncated && (
              <div className="type-meta px-3 py-1.5 text-muted-foreground-soft">
                Showing the newest {ISSUE_FETCH_LIMIT} issues — open Issues to search the rest
              </div>
            )}
          </CommandGroup>
        )}

        {projects.length > 0 && (
          <CommandGroup heading={<GroupLabel>Projects</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {projects.map((project) => (
              <CommandItem
                key={project.id}
                value={`${project.name} ${project.slug} project`}
                keywords={[project.status]}
                className={PALETTE_ITEM_CLASS}
                data-href={`/issues?project=${project.id}`}
                onSelect={() => go(`/issues?project=${project.id}`, project.name, "Projects")}
              >
                {/* A project carries a real icon + colour, and every other
                    surface draws them (project-card-detail). The palette
                    used to paint one generic folder for all of them, which
                    made a list of projects look like a list of one thing. */}
                <span data-project-icon={project.icon ?? "folder"}>
                  <CrewIcon
                    icon={project.icon || "folder"}
                    color={project.color || "blue"}
                    size="sm"
                    className="h-5 w-5 rounded-md [&>svg]:h-3 [&>svg]:w-3"
                  />
                </span>
                <span className="type-row flex-1 truncate">{project.name}</span>
                <span className="type-meta text-muted-foreground-soft">{project.issue_count} issues</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {pages.length > 0 && (
          <CommandGroup heading={<GroupLabel>Artifacts</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {pages.map((p) => {
              const context = pageContextOf(p)
              const href = pageHref(p.view.slug)
              return (
                <CommandItem
                  key={p.view.id}
                  // The slug trails the name so two pages called the same
                  // thing in different folders or crews stay two rows.
                  value={`${p.view.name} ${p.view.slug} page`}
                  keywords={[context ?? "", p.hasApplication ? "app application" : ""]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, p.view.name, "Artifacts")}
                >
                  {/* The page's own avatar (#2563), as the rail draws it: its
                      colour when it has one, the muted text colour otherwise —
                      a class here would override the palette's. */}
                  <PageGlyph
                    icon={p.view.icon}
                    color={p.view.color}
                    className={cn("h-4 w-4", !p.view.color && "text-muted-foreground")}
                  />
                  <span className="type-row flex-1 truncate">{p.view.name}</span>
                  {p.hasApplication && (
                    <span className="type-meta rounded border border-border/60 px-1 leading-4 text-muted-foreground-soft">
                      app
                    </span>
                  )}
                  {context && (
                    <span className="type-meta max-w-[140px] truncate text-muted-foreground-soft">{context}</span>
                  )}
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {agents.length > 0 && (
          <CommandGroup heading={<GroupLabel>Agents</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {agents.map((agent) => (
              <CommandItem
                key={agent.id}
                value={`${agent.name} ${agent.slug} agent`}
                keywords={[agent.role_title ?? "", agent.crew?.name ?? "", agent.status]}
                className={PALETTE_ITEM_CLASS}
                data-href={`/crews?agent=${encodeURIComponent(agent.slug)}`}
                onSelect={() => go(`/crews?agent=${encodeURIComponent(agent.slug)}`, agent.name, "Agents")}
              >
                <AgentAvatar
                  seed={agent.avatar_seed || agent.name}
                  style={agent.avatar_style || agent.crew?.avatar_style}
                  avatarUrl={agent.avatar_url}
                  className="h-5 w-5 rounded-full shrink-0"
                />
                <span className="type-row flex-1 truncate">{agent.name}</span>
                {agent.crew && (
                  <span className="type-meta flex max-w-[140px] items-center gap-1.5 truncate text-muted-foreground-soft">
                    <span
                      className="h-2 w-2 rounded-full shrink-0"
                      style={{ backgroundColor: getCrewDotColor(agent.crew.color) }}
                    />
                    {agent.crew.name}
                  </span>
                )}
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {crews.length > 0 && (
          <CommandGroup heading={<GroupLabel>Crews</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {crews.map((crew) => (
              <CommandItem
                key={crew.id}
                value={`${crew.name} ${crew.slug} crew`}
                className={PALETTE_ITEM_CLASS}
                data-href={`/crews?crew=${encodeURIComponent(crew.slug)}`}
                onSelect={() => go(`/crews?crew=${encodeURIComponent(crew.slug)}`, crew.name, "Crews")}
              >
                <CrewIcon icon={crew.icon || "briefcase"} color={crew.color} size="sm" className="h-5 w-5 rounded-md [&>svg]:h-3 [&>svg]:w-3" />
                <span className="type-row flex-1 truncate">{crew.name}</span>
                <span className="type-meta text-muted-foreground-soft">
                  {crew._count.agents} agent{crew._count.agents !== 1 ? "s" : ""}
                </span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {skills.length > 0 && (
          <CommandGroup heading={<GroupLabel>Skills</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {skills.map((skill) => (
              <CommandItem
                key={skill.id}
                value={`${skill.display_name ?? skill.name} ${skill.slug} skill`}
                keywords={[skill.category]}
                className={PALETTE_ITEM_CLASS}
                data-href={entityHref({ kind: "skill", id: skill.id })}
                onSelect={() => go(entityHref({ kind: "skill", id: skill.id }), skill.display_name ?? skill.name, "Skills")}
              >
                <Zap className="h-4 w-4 text-muted-foreground" />
                <span className="type-row flex-1 truncate">{skill.display_name ?? skill.name}</span>
                <span className="type-meta capitalize text-muted-foreground-soft">{skill.category.toLowerCase()}</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {credentials.length > 0 && (
          <CommandGroup heading={<GroupLabel>Credentials</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {credentials.map((cred) => (
              <CommandItem
                key={cred.id}
                value={`${cred.name} credential`}
                keywords={[cred.provider, cred.type]}
                className={PALETTE_ITEM_CLASS}
                data-href={`/credentials?id=${encodeURIComponent(cred.id)}`}
                onSelect={() => go(`/credentials?id=${encodeURIComponent(cred.id)}`, cred.name, "Credentials")}
              >
                {/* Same brand registry /credentials draws from, so a GitHub
                    token wears the GitHub mark here too. */}
                <CredentialBrand provider={cred.provider} />
                <span className="type-row flex-1 truncate">{cred.name}</span>
                <span className="type-meta text-muted-foreground-soft">
                  {PROVIDER_LABELS[cred.provider] ?? cred.provider}
                </span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {routines.length > 0 && (
          <CommandGroup heading={<GroupLabel>Routines</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {routines.map((routine) => (
              <CommandItem
                key={routine.id}
                value={`${routine.name} ${routine.slug} routine`}
                keywords={[routine.status, routine.description ?? ""]}
                className={PALETTE_ITEM_CLASS}
                data-href={routineHref(routine.slug)}
                onSelect={() => go(routineHref(routine.slug), routine.name || routine.slug, "Routines")}
              >
                <CalendarClock className="h-4 w-4 text-muted-foreground" />
                <span className="type-row flex-1 truncate">{routine.name || routine.slug}</span>
                <span className="type-meta font-mono text-muted-foreground-soft">{routine.slug}</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {missions.length > 0 && (
          <CommandGroup heading={<GroupLabel>Missions</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {missions.map((m) => {
              const href = `/missions/${encodeURIComponent(m.id)}/timeline`
              return (
                <CommandItem
                  key={m.id}
                  value={`${m.title} mission ${m.id}`}
                  keywords={[m.status, m.lead_agent_name ?? ""]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, m.title, "Missions")}
                >
                  <Target className="h-4 w-4 text-muted-foreground" />
                  <span className="type-row flex-1 truncate">{m.title}</span>
                  <span className="type-meta text-muted-foreground-soft">{m.lead_agent_name || m.status.toLowerCase()}</span>
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {(schedules.length > 0 || automations.length > 0) && (
          // A schedule or an automation has no page of its own: it lives in
          // its routine's Plan view, and a schedule row is anchored there.
          <CommandGroup heading={<GroupLabel>Schedules &amp; automations</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {schedules.map((sc) => {
              const href = routinePlanHref(sc.target_pipeline_slug!, sc.id)
              return (
                <CommandItem
                  key={`schedule-${sc.id}`}
                  value={`${sc.name} schedule ${sc.id}`}
                  keywords={[sc.target_pipeline_slug ?? "", sc.cron_expr ?? "", "cron"]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, sc.name, "Schedules")}
                >
                  <Timer className="h-4 w-4 text-muted-foreground" />
                  <span className="type-row flex-1 truncate">{sc.name}</span>
                  <span className="type-meta font-mono text-muted-foreground-soft">{sc.target_pipeline_slug}</span>
                </CommandItem>
              )
            })}
            {automations.map((a) => {
              const href = routinePlanHref(a.action!.routine_slug!)
              return (
                <CommandItem
                  key={`automation-${a.id}`}
                  value={`${a.name} automation ${a.id}`}
                  keywords={[a.event_type ?? "", a.action?.routine_slug ?? "", a.enabled ? "enabled" : "disabled"]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, a.name, "Automations")}
                >
                  <Zap className="h-4 w-4 text-muted-foreground" />
                  <span className="type-row flex-1 truncate">{a.name}</span>
                  <span className="type-meta font-mono text-muted-foreground-soft">{a.action?.routine_slug}</span>
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {members.length > 0 && (
          <CommandGroup heading={<GroupLabel>People</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {members.map((m) => {
              const name = m.user.full_name || m.user.email
              // Deep-link to the person, not just the roster: the Members
              // page reads ?member= and opens that person's panel.
              const href = `/settings/members?member=${encodeURIComponent(m.user.id)}`
              return (
                <CommandItem
                  key={m.id}
                  value={`${name} ${m.user.email} member person`}
                  keywords={[m.role.toLowerCase()]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, name, "People")}
                >
                  <UserAvatar
                    name={name}
                    email={m.user.email}
                    src={m.user.avatar_url ?? ""}
                    className="h-5 w-5"
                    textClassName="text-[9px]"
                  />
                  <span className="type-row flex-1 truncate">{name}</span>
                  <span className="type-meta text-muted-foreground-soft">{m.role}</span>
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {integrations.length > 0 && (
          <CommandGroup heading={<GroupLabel>Integrations</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {integrations.map((it) => (
              <CommandItem
                key={it.id}
                value={`${it.display_name || it.name} ${it.name} integration`}
                keywords={[it.transport, it.crew_name ?? ""]}
                className={PALETTE_ITEM_CLASS}
                // The one row here that still lands on an index, and not for
                // want of trying: /integrations reads only `tab` and `section`
                // (integrations-layout.tsx), so there is no per-integration
                // deep link to point at. Give that page one and this becomes a
                // one-line change, like every other group already is.
                data-href="/integrations?tab=tools"
                onSelect={() => go("/integrations?tab=tools", it.display_name || it.name, "Integrations")}
              >
                <IntegrationBrand name={it.icon || it.name} transport={it.transport} />
                <span className="type-row flex-1 truncate">{it.display_name || it.name}</span>
                <span className="type-meta text-muted-foreground-soft">
                  {it.crew_name || it.transport}
                </span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

        {crewTools.length > 0 && (
          <CommandGroup heading={<GroupLabel>Crew tools</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {crewTools.map((t) => {
              // The one integration list /integrations can open row by row.
              const href = `/integrations?tab=tools&section=crew-tools&server=${encodeURIComponent(t.id)}`
              const name = t.display_name || t.name
              return (
                <CommandItem
                  key={t.id}
                  value={`${name} ${t.name} ${t.crew_name} crew tool ${t.id}`}
                  keywords={[t.transport, "mcp", "integration"]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, name, "Crew tools")}
                >
                  <IntegrationBrand name={t.icon || t.name} transport={t.transport} />
                  <span className="type-row flex-1 truncate">{name}</span>
                  <span className="type-meta max-w-[140px] truncate text-muted-foreground-soft">{t.crew_name}</span>
                </CommandItem>
              )
            })}
          </CommandGroup>
        )}

        {/* v67's empty palette: Recent, Quick actions, Go to, Switch workspace.
            The settings pages are a search result, so they wait for a query. */}
        <CommandGroup heading={<GroupLabel>Go to</GroupLabel>} className={PALETTE_GROUP_CLASS}>
          {NAV_ITEMS.filter((item) => item.href !== "/admin" || isAdmin).map((item) => (
            <CommandItem
              key={item.href}
              value={`${item.title} go to page`}
              keywords={["navigate", "page", item.title.toLowerCase(), ...item.keywords]}
              className={PALETTE_ITEM_CLASS}
              data-href={item.href}
              onSelect={() => go(item.href, item.title, "Go to")}
            >
              <item.icon className="h-4 w-4 text-muted-foreground" />
              <span className="type-row">{item.title}</span>
            </CommandItem>
          ))}
        </CommandGroup>

        {typing && (
          <CommandGroup heading={<GroupLabel>Settings</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {settingsLinks.map((item) => {
              const href = item.href ?? `/settings?tab=${item.key}`
              return (
                <CommandItem
                  key={item.key}
                  value={`${item.label} settings`}
                  keywords={["settings", "preferences", item.label.toLowerCase()]}
                  className={PALETTE_ITEM_CLASS}
                  data-href={href}
                  onSelect={() => go(href, item.label, "Settings")}
                >
                  <item.icon className="h-4 w-4 text-muted-foreground" />
                  <span className="type-row">{item.label}</span>
                </CommandItem>
              )
            })}
        </CommandGroup>
        )}

        {otherWorkspaces.length > 0 && (
          <CommandGroup heading={<GroupLabel>Switch workspace</GroupLabel>} className={PALETTE_GROUP_CLASS}>
            {otherWorkspaces.map((w) => (
              <CommandItem
                key={w.id}
                value={`${w.name} ${w.slug ?? ""} workspace switch`}
                className={PALETTE_ITEM_CLASS}
                onSelect={() => runCommand(() => setWorkspaceId(w.id))}
              >
                <ArrowLeftRight className="h-4 w-4 text-muted-foreground" />
                <span className="type-row flex-1 truncate">{w.name}</span>
                <span className="type-meta text-muted-foreground-soft">Workspace</span>
              </CommandItem>
            ))}
          </CommandGroup>
        )}

      </CommandList>

      {/* The kit's footer strip. The palette is the one surface here whose
          whole interaction is the keyboard, and it was the one that never
          said so. */}
      <div
        data-testid="palette-hints"
        className="flex items-center gap-3 border-t border-foreground/[0.06] px-3 py-1.5"
      >
        <PaletteHint keys={["↑", "↓"]}>navigate</PaletteHint>
        <PaletteHint keys={["↵"]}>open</PaletteHint>
        <PaletteHint keys={["esc"]}>close</PaletteHint>
      </div>
    </CommandDialog>
  )
}

/** One catalog row: what it is, and on the right where it lives. */
function DestinationRow({ d, onSelect }: { d: PaletteDestination; onSelect: () => void }) {
  return (
    <CommandItem
      // The trail rides in the value so "general danger" or "integrations
      // slack" both land; the id keeps two rows with one title distinct.
      value={`${d.title} ${d.trail} ${d.id}`}
      keywords={d.keywords}
      className={PALETTE_ITEM_CLASS}
      data-href={d.href}
      onSelect={onSelect}
    >
      <d.icon className="h-4 w-4 text-muted-foreground" />
      <span className="type-row flex-1 truncate">{d.title}</span>
      <span className="type-meta max-w-[220px] truncate text-muted-foreground-soft">{d.trail}</span>
    </CommandItem>
  )
}

function PaletteHint({ keys, children }: { keys: string[]; children: React.ReactNode }) {
  return (
    <span className="type-meta flex items-center gap-1 text-muted-foreground-soft">
      {keys.map((k) => (
        <kbd
          key={k}
          className="flex h-4 min-w-[16px] items-center justify-center rounded border border-foreground/[0.08] bg-foreground/[0.03] px-1 font-mono text-[10px] leading-none"
        >
          {k}
        </kbd>
      ))}
      {children}
    </span>
  )
}
