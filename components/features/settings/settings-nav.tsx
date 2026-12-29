"use client"

import { useMemo, useState, type Ref } from "react"
import {
  User, Building, Users, Volume2, Palette, MonitorSmartphone,
  Link2, Activity, Shield, KeyRound, ChevronRight, Waypoints,
} from "lucide-react"
import { useRouter } from "next/navigation"
import { isAdminTier, isManagerTier } from "@/lib/permissions/tiers"
import type { LucideIcon } from "lucide-react"
import {
  SidebarToolbar,
  SidebarSearch,
  SidebarSection,
  SidebarRow,
} from "@/components/layout/sidebar-kit"
import { SecondaryPanel } from "@/components/layout/secondary-panel"
import { SidebarRowTile } from "@/components/layout/row-tile"
import { usePageSaveGuard } from "@/components/ui/page-save-bar"

interface NavItem {
  key: string
  label: string
  icon: LucideIcon
  badge?: string
  // Role gate for the row. Absent = visible to everyone.
  //
  // A row is hidden ONLY when the role can neither act nor usefully read the
  // section; a section the role can read but not change stays in the nav and
  // renders read-only. Hiding a readable section costs a user real
  // information ("how many crews does this workspace have?") to save them a
  // disabled button, which is the wrong trade.
  //
  // Gate on lib/permissions/tiers, never on CASL: CASL disagrees with the
  // server's route tiers on crews and members (see that module's header).
  visibleTo?: (role: string | null | undefined) => boolean
  /**
   * Set false for a section whose backing feature is not built yet. Unlike
   * `visibleTo` this is not about the caller — nobody sees it, at any role.
   * Hiding beats shipping a screen that can only ever be empty: an empty
   * state reads as "nothing yet, check back", which is a promise the
   * backend cannot keep.
   */
  enabled?: boolean
  /**
   * A nested page (components/layout/drill-page) instead of a pane: the row
   * navigates there and carries a chevron, so the reader expects a bigger
   * page with its own side panel rather than another card.
   */
  href?: string
}

interface NavSection {
  label: string
  subtitle?: string
  items: NavItem[]
}

const sections: NavSection[] = [
  {
    label: "Account",
    items: [
      { key: "profile", label: "Profile", icon: User },
      // Theme, accent, density and motion. The top-bar user menu offers the
      // two quick ones inline and links here for the rest.
      { key: "appearance", label: "Appearance", icon: Palette },
      { key: "sounds", label: "Notification sounds", icon: Volume2 },
      // Browser sessions and CLI tokens: everything that can act as you.
      // Its own row (it used to be the last card on Profile) so "where do I
      // revoke that token" has an answer in the nav and a deep link
      // (/settings?tab=sessions) the user menu can point at.
      { key: "sessions", label: "Sessions & tokens", icon: MonitorSmartphone },
      // Hidden until peer-card extraction actually exists. The routine runs
      // daily and the endpoints are real, but the extractor wired in
      // production is consolidate.NoopExtractor (cmd/crewship/cmd_start.go)
      // — it returns empty content, which SyncPeerCard skips rather than
      // writes. So the card list can never be non-empty, and "No peer cards
      // on file" tells the user to wait for something that will not come.
      // Flip to true in the same PR that wires the aux-LLM extractor; the
      // section, its endpoints and its tests are all kept working.
      { key: "privacy", label: "Privacy", icon: Shield, enabled: false },
    ],
  },
  {
    label: "Workspace",
    items: [
      // General stays open to everyone: identity, usage counts and the
      // workspace-wide switches are readable at any tier, the forms inside go
      // read-only for non-admins.
      { key: "general", label: "General", icon: Building },
      // What this settings page is FOR: the workspace itself, its people, and
      // the record of what they did. Everything that configures an object
      // lives with that object —
      //   · crew container limits / network policy → /crews → crew → Settings
      //   · notification channels + preferences    → /integrations
      //   · credentials                            → /credentials
      //   · auxiliary models, providers, limits    → /admin
      // A second editor for someone else's object is how the two drift apart;
      // the crew one already had, hiding `allow_private_endpoints` from anyone
      // who edited egress from here.
      //
      // Ungated since the rewrite: this used to be a bare create form, which
      // is nothing to look at without the rights to submit it. It is now the
      // link GRAPH — which crews may hand work to which — and that is exactly
      // what a MEMBER debugging "why can my agent not reach that crew" needs
      // to read. The controls inside go read-only below MANAGER, matching the
      // rule at the top of this file. Named "Crew links" and not
      // "Connections": Integrations owns that word for the services this
      // instance is wired into.
      { key: "connections", label: "Crew links", icon: Link2, href: "/settings/crew-links" },
      // The roster is readable by every role; the invite/role controls inside
      // are gated separately. A nested page (/settings/members) like Crew
      // links: filtering people by role and capability needs its own panel.
      { key: "members", label: "Members", icon: Users, href: "/settings/members" },
      // One person's access and the server's reason for it, read-only. The
      // endpoint answers OWNER and ADMIN only (memberAccessTarget), so the
      // row is hidden below that instead of opening on a refusal.
      { key: "access-overview", label: "Access overview", icon: Waypoints, visibleTo: isAdminTier, href: "/settings/access" },
      // Workspace-wide secret policy (PRD-CREDENTIALS-V2-2026 §2.6). MANAGER
      // reads it — they have to know the rules they work under — and the
      // controls inside go read-only for them and for ADMIN, because the
      // reveal switch is OWNER-only server-side. MEMBER and VIEWER cannot
      // read the policy at all (GET is MANAGER+), so the row is hidden
      // rather than rendered over a 403.
      { key: "access-secrets", label: "Access & Secrets", icon: KeyRound, visibleTo: isManagerTier },
      // Lifecycle hooks are paused (internal/hooks/paused.go) and not listed.
      // /settings/hooks still answers, with the notice, for old links.
      // GET /api/v1/audit is ADMIN+ (router_admin.go authedAdmin, audit.go
      // canRole("manage")); below that the pane could only show a 403 — the
      // one section where hiding beats read-only.
      { key: "audit", label: "Audit Log", icon: Activity, visibleTo: isAdminTier, href: "/settings/audit" },
    ],
  },
]

/**
 * Whether `role` may see the settings section `key`.
 *
 * Exported so the layout can apply the SAME rule to a `?tab=` deep link —
 * /settings?tab=audit as a MEMBER must not open a pane with no row in the nav
 * to go back to. Unknown keys are not this gate's business (the URL parser
 * already maps them to Profile), so they pass.
 */
export function isSettingsSectionVisible(key: string, role: string | null | undefined): boolean {
  const item = sections.flatMap((s) => s.items).find((i) => i.key === key)
  if (item?.enabled === false) return false
  return item?.visibleTo?.(role) ?? true
}

/**
 * Every settings section `role` may see, flattened, in nav order.
 *
 * Exported for the ⌘K palette, which offers the same sections as deep links.
 * It used to keep its own hardcoded copy of this list, and the copy drifted
 * exactly as copies do: it advertised Privacy (enabled: false — nobody sees
 * it, at any role), offered Audit Log to every role (MANAGER+ here, so the
 * layout silently bounced a MEMBER to Profile) and had never heard of Access
 * & Secrets. One list, one gate.
 */
export function visibleSettingsSections(
  role: string | null | undefined,
): Array<{ key: string; label: string; icon: LucideIcon; href?: string }> {
  return sections
    .flatMap((s) => s.items)
    .filter((i) => isSettingsSectionVisible(i.key, role))
    .map(({ key, label, icon, href }) => ({ key, label, icon, href }))
}

interface SettingsNavProps {
  activeTab: string
  onTabChange: (tab: string) => void
  workspaceName?: string
  /** Caller's workspace role. The nav owns the per-section rule; the layout
   *  passes the raw role rather than one boolean per gated section. */
  role?: string | null
  /** Phone, nothing open yet: the list is the page (list → detail → back). */
  phoneInline?: boolean
  /** The search the list comes back with (phone pilot: kept while a section is open). */
  initialQuery?: string
  onQueryChange?: (query: string) => void
  /** The sections list's scroller, so the page can keep its position. */
  scrollRef?: Ref<HTMLElement>
}

export function SettingsNav({ activeTab, onTabChange, workspaceName, role, phoneInline = false, initialQuery = "", onQueryChange, scrollRef }: SettingsNavProps) {
  const router = useRouter()
  // Switching section unmounts the cards; with edits pending, ask first.
  const guard = usePageSaveGuard()
  // Universal search doubles as a command-finder here — type "audit" to jump
  // straight to Audit Log. Filters the nav live; Enter opens the first match.
  const [query, setQueryState] = useState(initialQuery)
  const setQuery = (q: string) => {
    setQueryState(q)
    onQueryChange?.(q)
  }
  const q = query.trim().toLowerCase()

  const filtered = useMemo(
    () =>
      sections
        .map((s) => ({
          ...s,
          items: s.items.filter(
            // Role gate first, so search can never surface a hidden row.
            (i) => isSettingsSectionVisible(i.key, role) && (!q || i.label.toLowerCase().includes(q)),
          ),
        }))
        .filter((s) => s.items.length > 0),
    [q, role],
  )

  const firstMatch = filtered[0]?.items[0]?.key

  return (
    // The one secondary panel (Harbor 2): a 272 px column with a remembered
    // collapse, and a bottom sheet from the top bar's panel button on a phone.
    <SecondaryPanel kind="list" id="settings" label="Settings navigation" phoneInline={phoneInline}>
      <SidebarToolbar>
        <SidebarSearch
          value={query}
          onValueChange={setQuery}
          placeholder="Search settings…"
          onKeyDown={(e) => {
            if (e.key !== "Enter" || !firstMatch) return
            const href = filtered[0]?.items[0]?.href
            guard(() => (href ? router.push(href) : onTabChange(firstMatch)))
          }}
        />
      </SidebarToolbar>

      <nav ref={scrollRef} className="min-h-0 flex-1 overflow-y-auto pb-4" aria-label="Settings sections">
        {filtered.map((section) => (
          <SidebarSection
            key={section.label}
            // The workspace group is named after the workspace (Harbor 2), so
            // the panel says WHICH workspace these settings change.
            label={section.label === "Workspace" && workspaceName ? workspaceName : section.label}
          >
            {section.items.map((item) => {
              const isActive = item.key === activeTab
              return (
                <SidebarRow
                  key={item.key}
                  selected={isActive}
                  onSelect={() => guard(() => (item.href ? router.push(item.href) : onTabChange(item.key)))}
                  aria-label={item.label}
                  // v67 `.pr.set`: a 34 px row (2.2885rem at the 14.857 px root of
                  // the Small text size) with a 24 px tile and a 13 px label.
                  className="h-[2.2885rem] py-0"
                >
                  <SidebarRowTile icon={item.icon} active={isActive} />
                  <span className="flex-1 truncate text-control">{item.label}</span>
                  {item.badge === "P2" && (
                    <span className="ml-auto shrink-0 text-micro tabular-nums text-sidebar-foreground/40">P2</span>
                  )}
                  {item.href && <ChevronRight className="ml-auto h-3.5 w-3.5 shrink-0 opacity-50" aria-hidden />}
                  {item.badge === "OWNER" && (
                    <span className="ml-auto shrink-0 text-micro text-sidebar-foreground/60">Owner</span>
                  )}
                </SidebarRow>
              )
            })}
          </SidebarSection>
        ))}
      </nav>
    </SecondaryPanel>
  )
}
