import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, cleanup, fireEvent, waitFor } from "@testing-library/react"

import { SettingsNav, isSettingsSectionVisible } from "../settings-nav"

// The Settings sidebar used to list every workspace section to every role.
// A MEMBER was offered Connections (a roleCreate route) and Audit Log — which
// they cannot even READ server-side, so the tab opened an empty pane.
//
// The rule: hide a row only when the role can neither act nor usefully read.
// Everything else stays visible and renders read-only, because "the workspace
// has 3 crews and 12 members" is information a MEMBER is entitled to.

// Privacy is deliberately absent — it is `enabled: false` until peer-card
// extraction stops being a no-op. See the dedicated test below.
const ACCOUNT_ITEMS = ["Profile", "Appearance", "Notification sounds", "Sessions & tokens"]
const WORKSPACE_ITEMS = [
  "General",
  "Crew links",
  "Members",
  "Access overview",
  "Access & Secrets",
  "Audit Log",
]

// Sections that moved to the page that owns the object they configure. A nav
// row promises a pane; these have none, so the row is gone and only the
// `?tab=` key survives for old links (see the redirect tests at the bottom).
const MOVED_AWAY = ["Notifications", "Notification Prefs", "Crews & Containers"]

function renderNav(role: string | null) {
  return render(<SettingsNav activeTab="profile" onTabChange={vi.fn()} role={role} />)
}

/** Nav rows are SidebarRow → role="button" with the label as aria-label. */
function row(label: string) {
  return screen.queryByRole("button", { name: label })
}

describe("SettingsNav visibility by role", () => {
  beforeEach(() => cleanup())

  it("shows an OWNER every section", () => {
    renderNav("OWNER")
    for (const label of [...ACCOUNT_ITEMS, ...WORKSPACE_ITEMS]) {
      expect(row(label), `OWNER should see ${label}`).toBeTruthy()
    }
  })

  it("hides Audit Log and Access & Secrets from a MEMBER", () => {
    renderNav("MEMBER")
    // Neither is readable below MANAGER server-side, so both panes would
    // render empty — the one case where hiding beats read-only.
    expect(row("Audit Log")).toBeNull()
    expect(row("Access & Secrets")).toBeNull()
  })

  it("keeps General, Crew links and Members visible to a MEMBER", () => {
    renderNav("MEMBER")
    // Read-only, but readable: workspace identity + counts, the link graph
    // (which answers "why can my agent not reach that crew"), the roster.
    for (const label of ["General", "Crew links", "Members", ...ACCOUNT_ITEMS]) {
      expect(row(label), `MEMBER should still see ${label}`).toBeTruthy()
    }
  })

  // GET /api/v1/audit is ADMIN+, so a MANAGER could only ever see a 403.
  it("gives a MANAGER Crew links but not Audit Log; an ADMIN gets both", () => {
    renderNav("MANAGER")
    expect(row("Crew links")).toBeTruthy()
    expect(row("Audit Log")).toBeNull()
    cleanup()
    renderNav("ADMIN")
    expect(row("Audit Log")).toBeTruthy()
  })

  // Another person's access is for OWNER and ADMIN; the server 404s the rest.
  it("offers Access overview to an OWNER and an ADMIN only", () => {
    for (const [role, visible] of [["OWNER", true], ["ADMIN", true], ["MANAGER", false], ["MEMBER", false], ["VIEWER", false], [null, false]] as const) {
      cleanup()
      renderNav(role)
      expect(row("Access overview") !== null, String(role)).toBe(visible)
    }
  })

  it("offers no row for a section that moved, at any role", () => {
    // Notifications and the preference matrix live on /integrations; crew
    // container limits and network policy live on the crew's own Settings tab,
    // where the rest of that crew's configuration already is. A nav row that
    // only bounces you elsewhere is a promise of a pane that does not exist.
    for (const role of ["OWNER", "ADMIN", "MANAGER", "MEMBER", "VIEWER"]) {
      cleanup()
      renderNav(role)
      for (const label of MOVED_AWAY) {
        expect(row(label), `${role} should not see ${label}`).toBeNull()
      }
    }
  })

  it("no longer offers Auxiliary Models at any role — it lives in Admin now", () => {
    // It reported process-wide config from a workspace-scoped screen, so a
    // new workspace never changed it. Admin → Keeper is where the governance
    // panel that overrides those judges already lives.
    for (const role of ["OWNER", "ADMIN", "MANAGER", "MEMBER"]) {
      cleanup()
      renderNav(role)
      expect(row("Auxiliary Models"), `${role} should not see it`).toBeNull()
    }
  })

  it("treats a VIEWER like a MEMBER for the manager-tier sections", () => {
    renderNav("VIEWER")
    expect(row("Audit Log")).toBeNull()
    expect(row("Access & Secrets")).toBeNull()
    expect(row("Members")).toBeTruthy()
    expect(row("Crew links")).toBeTruthy()
  })

  it("hides gated rows while the role is still unknown", () => {
    // Showing a row and retracting it a beat later is worse than showing it
    // late — matches isAdminTier/isManagerTier's own null handling.
    renderNav(null)
    expect(row("Audit Log")).toBeNull()
    expect(row("Access & Secrets")).toBeNull()
    expect(row("Profile")).toBeTruthy()
  })

  it("never leaks a hidden row through the search filter", () => {
    render(<SettingsNav activeTab="profile" onTabChange={vi.fn()} role="MEMBER" />)
    // Typing "audit" in the command-finder must not resurrect the tab.
    fireEvent.change(screen.getByPlaceholderText("Search settings…"), { target: { value: "audit" } })
    expect(row("Audit Log")).toBeNull()
  })
})

describe("isSettingsSectionVisible", () => {
  it("agrees with the rendered nav", () => {
    expect(isSettingsSectionVisible("audit", "MEMBER")).toBe(false)
    // GET /api/v1/audit is ADMIN+ (router_admin.go, audit.go canRole("manage")):
    // a MANAGER only ever got a 403 pane.
    expect(isSettingsSectionVisible("audit", "MANAGER")).toBe(false)
    expect(isSettingsSectionVisible("audit", "ADMIN")).toBe(true)
    // The link graph reads at any tier; only its controls are MANAGER+.
    expect(isSettingsSectionVisible("connections", "MEMBER")).toBe(true)
    expect(isSettingsSectionVisible("general", "MEMBER")).toBe(true)
    expect(isSettingsSectionVisible("members", "VIEWER")).toBe(true)
  })

  it("leaves ungated keys alone", () => {
    // Unknown keys are the URL parser's problem, not the gate's.
    expect(isSettingsSectionVisible("profile", null)).toBe(true)
    expect(isSettingsSectionVisible("does-not-exist", "MEMBER")).toBe(true)
  })

  it("lets a moved section's key through so the redirect can run", () => {
    // The gate must not swallow `?tab=crews` into the Profile fallback — the
    // layout has to see the key to know where the section went.
    for (const key of ["notifications", "notification-prefs", "crews", "members"]) {
      expect(isSettingsSectionVisible(key, "MEMBER"), key).toBe(true)
    }
  })

  // Peer-card extraction runs NoopExtractor in production, so the Privacy
  // pane can only ever be empty. `enabled: false` outranks role entirely —
  // an OWNER must not see it either, or the "nothing yet, check back"
  // reading of the empty state simply moves up the org chart.
  it("hides a section whose backing feature is not built, at every role", () => {
    for (const role of ["OWNER", "ADMIN", "MANAGER", "MEMBER", "VIEWER", null]) {
      expect(isSettingsSectionVisible("privacy", role), `privacy for ${role}`).toBe(false)
    }
  })
})

/* ------------------------------------------------------- deep-link fallback */

const h = vi.hoisted(() => ({ role: "MEMBER" as string | null, replace: vi.fn(), push: vi.fn() }))

// The global setup mock hands out a fresh router per call, which cannot be
// asserted on. This one keeps the same `replace` so a redirect is observable.
vi.mock("next/navigation", () => ({
  useRouter: () => ({
    replace: h.replace,
    push: h.push,
    prefetch: vi.fn(),
    back: vi.fn(),
    forward: vi.fn(),
    refresh: vi.fn(),
  }),
  // Reads the real location, so the history.replaceState calls below still
  // set the URL under test — and so this models the browser, where
  // useSearchParams reflects the current url rather than an empty set.
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/settings",
}))

vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "w1", role: h.role, loading: false }),
}))
vi.mock("@/hooks/use-auth", () => ({
  useAuth: () => ({
    session: { user: { id: "u1", name: "Ada", email: "ada@example.com" } },
    signOut: vi.fn().mockResolvedValue(undefined),
    refresh: vi.fn(),
  }),
}))
vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({ abilities: { can: () => false }, hasCapability: () => false }),
}))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("@/lib/api-fetch", () => ({
  apiFetch: vi.fn(async (url: string) => ({
    ok: true,
    status: 200,
    json: async () =>
      url.includes("/members")
        ? []
        : { id: "w1", name: "Acme", slug: "acme", preferred_language: null, _count: { crews: 1, agents: 2, members: 3 } },
  })),
}))
// Sections are stubbed: this test is about which pane the router picks, not
// about what the panes fetch.
vi.mock("../sections/profile-section", () => ({
  ProfileSection: () => <div data-testid="profile-section" />,
}))
vi.mock("../sections/access-secrets-section", () => ({
  AccessSecretsSection: () => <div data-testid="access-secrets-section" />,
}))
vi.mock("../sections/crew-audit-section", () => ({
  CrewAuditSection: () => <div data-testid="audit-section" />,
}))

describe("SettingsLayout deep-link into a hidden section", () => {
  beforeEach(() => cleanup())

  it("falls back to Profile when a MEMBER opens a hidden section that has no page of its own", async () => {
    h.role = "MEMBER"
    window.history.replaceState(null, "", "/settings?tab=access-secrets")
    const { SettingsLayout } = await import("../settings-layout")
    render(<SettingsLayout />)

    // Not a blank pane, and not the section either.
    await waitFor(() => expect(screen.getByTestId("profile-section")).toBeTruthy())
    expect(screen.queryByTestId("access-secrets-section")).toBeNull()
    // The sub-bar names the section you actually landed on.
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Settings / Profile")
  })

  // ODCH-SET-10: Audit log is a page of its own that explains who may read
  // it. A MEMBER or MANAGER following ?tab=audit gets that sentence, the same
  // as typing /settings/audit, not a silent landing on Profile.
  for (const role of ["MEMBER", "MANAGER"]) {
    it(`forwards ${role}'s ?tab=audit to the Audit log page, which says who may read it`, async () => {
      h.role = role
      h.replace.mockClear()
      window.history.replaceState(null, "", "/settings?tab=audit")
      const { SettingsLayout } = await import("../settings-layout")
      render(<SettingsLayout />)

      await waitFor(() => expect(h.replace).toHaveBeenCalledWith("/settings/audit"))
      expect(screen.queryByTestId("profile-section")).toBeNull()
      expect(screen.queryByTestId("audit-section")).toBeNull()
    })
  }

  // The Audit log is a nested page now (/settings/audit); an old ?tab=audit
  // link from a role that can read it lands there.
  it("forwards ?tab=audit to the Audit log page for a role that can read it", async () => {
    h.role = "OWNER"
    h.replace.mockClear()
    window.history.replaceState(null, "", "/settings?tab=audit")
    const { SettingsLayout } = await import("../settings-layout")
    render(<SettingsLayout />)

    await waitFor(() => expect(h.replace).toHaveBeenCalledWith("/settings/audit"))
  })
})

/* ------------------------------------------------------- moved-section links */

describe("SettingsLayout deep-link into a section that moved", () => {
  beforeEach(() => {
    cleanup()
    h.replace.mockClear()
    h.role = "OWNER"
  })

  const cases: Array<[string, string]> = [
    ["notifications", "/integrations?tab=notifications&section=connections"],
    ["notification-prefs", "/integrations?tab=notifications&section=preferences"],
    ["crews", "/crews"],
    ["members", "/settings/members"],
  ]

  for (const [tab, href] of cases) {
    it(`sends ?tab=${tab} to ${href}`, async () => {
      window.history.replaceState(null, "", `/settings?tab=${tab}`)
      const { SettingsLayout } = await import("../settings-layout")
      render(<SettingsLayout />)

      // The bookmark keeps resolving; it just lands where the object lives now.
      await waitFor(() => expect(h.replace).toHaveBeenCalledWith(href))
      // …and never renders the Profile pane behind the jump.
      expect(screen.queryByTestId("profile-section")).toBeNull()
    })
  }
})

// Members is a nested page now. The ⌘K palette, docs and old bookmarks linked
// to ONE person (?tab=members&member=…); forwarding to the bare roster would
// drop which person they meant.
describe("SettingsLayout — an old link to one member", () => {
  beforeEach(() => {
    cleanup()
    h.replace.mockClear()
    h.role = "MEMBER"
  })

  it("carries ?member= to the Members page", async () => {
    window.history.replaceState(null, "", "/settings?tab=members&member=u-fredy")
    const { SettingsLayout } = await import("../settings-layout")
    render(<SettingsLayout />)
    await waitFor(() => expect(h.replace).toHaveBeenCalledWith("/settings/members?member=u-fredy"))
    // The no-JS floor points at the same place.
    expect(screen.getByRole("link", { name: /go to members/i })).toHaveAttribute("href", "/settings/members?member=u-fredy")
  })
})

describe("SettingsNav — nested pages", () => {
  beforeEach(() => {
    cleanup()
    h.push.mockClear()
  })

  it("lists the workspace sections in order, Members right after Crew links", () => {
    renderNav("OWNER")
    const labels = Array.from(document.querySelectorAll("nav [role=button]")).map((el) => el.getAttribute("aria-label"))
    expect(labels.slice(labels.indexOf("General"))).toEqual(["General", "Crew links", "Members", "Access overview", "Access & Secrets", "Audit Log"])
  })

  it("opens Members as its own page, with the chevron a nested page carries", () => {
    renderNav("MEMBER")
    const members = row("Members")!
    expect(members.querySelector(".lucide-chevron-right")).toBeTruthy()
    fireEvent.click(members)
    expect(h.push).toHaveBeenCalledWith("/settings/members")
  })
})

// ── A second deep link, while Settings stays mounted ────────────────────────
//
// The tab was read once, in a useState initializer. Standing on
// /settings?tab=members and following another settings link — from ⌘K, from a
// doc, from anywhere — changed the URL and nothing else, because this layout
// does not unmount between them.
describe("SettingsLayout — a changed link on a mounted page", () => {
  beforeEach(() => cleanup())

  it("follows a later ?tab= without a remount", async () => {
    h.role = "OWNER"
    window.history.replaceState(null, "", "/settings?tab=access-secrets")
    const { SettingsLayout } = await import("../settings-layout")
    const { rerender } = render(<SettingsLayout />)
    await waitFor(() => expect(screen.getByTestId("access-secrets-section")).toBeTruthy())

    // A client-side navigation: the URL changes under a mounted layout.
    window.history.replaceState(null, "", "/settings?tab=profile")
    rerender(<SettingsLayout />)
    await waitFor(() => expect(screen.getByTestId("profile-section")).toBeTruthy())
    expect(screen.queryByTestId("access-secrets-section")).toBeNull()
  })

  it("does not re-apply the same link when something else rerenders", async () => {
    // setActiveTab writes the URL with history.replaceState precisely so it
    // does NOT navigate. Re-reading an unchanged URL must not undo a click.
    h.role = "OWNER"
    window.history.replaceState(null, "", "/settings?tab=access-secrets")
    const { SettingsLayout } = await import("../settings-layout")
    const { rerender } = render(<SettingsLayout />)
    await waitFor(() => expect(screen.getByTestId("access-secrets-section")).toBeTruthy())

    rerender(<SettingsLayout />)
    rerender(<SettingsLayout />)
    expect(screen.getByTestId("access-secrets-section")).toBeTruthy()
  })
})

describe("SettingsNav — Account order", () => {
  beforeEach(() => cleanup())

  // The user menu deep-links to Appearance and Sessions & tokens; in the nav
  // they read as one personal group: who you are, how it looks, how it
  // sounds, what can act as you.
  it("lists Profile, Appearance, Notification sounds, Sessions & tokens in that order", () => {
    renderNav("MEMBER")
    const labels = Array.from(document.querySelectorAll("nav [role=button]"))
      .map((el) => el.getAttribute("aria-label"))
      .filter((l): l is string => ACCOUNT_ITEMS.includes(l ?? ""))
    expect(labels).toEqual(ACCOUNT_ITEMS)
  })

  it("offers both new sections to every role, before the role is known too", () => {
    for (const role of [null, "VIEWER", "MEMBER", "OWNER"]) {
      expect(isSettingsSectionVisible("appearance", role), String(role)).toBe(true)
      expect(isSettingsSectionVisible("sessions", role), String(role)).toBe(true)
    }
  })
})
