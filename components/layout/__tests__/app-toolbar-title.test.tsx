import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, cleanup } from "@testing-library/react"

// The global next/navigation mock in vitest.setup.ts pins usePathname to "/".
// The toolbar title is *derived from the route*, so this suite needs to drive
// the pathname per case — hence a local mock over a mutable let.
let pathname = "/"
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), back: vi.fn(), prefetch: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => pathname,
}))

let settingsTab: string | null = null

vi.mock("@/hooks/use-auth", () => ({
  useIsInstanceAdmin: () => true,
  useAuth: () => ({
    session: { user: { name: "Demo User", email: "demo@crewship.ai" } },
    signOut: vi.fn().mockResolvedValue(undefined),
  }),
}))
vi.mock("@/hooks/use-realtime", () => ({ useRealtime: () => ({ status: "connected" }) }))
vi.mock("@/hooks/use-engine-status", () => ({ useEngineStatus: () => ({ status: "connected" }) }))
vi.mock("@/hooks/use-crews-status", () => ({ useCrewsStatus: () => null }))
vi.mock("@/hooks/use-provisioning-status", () => ({ useProvisioningStatus: () => null }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test" }) }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: "OWNER" }) }))
vi.mock("@/lib/store", () => ({
  useAppStore: (selector: (s: { settingsTab: string | null; breadcrumbs: unknown[] }) => unknown) =>
    selector({ settingsTab, breadcrumbs: [] }),
}))

vi.mock("@/components/features/inbox/inbox-bell", () => ({ InboxBell: () => null }))
vi.mock("@/components/layout/crewship-brand", () => ({ CrewshipMenu: () => null }))
vi.mock("@/components/features/activity/activity-bell", () => ({ ActivityBell: () => null }))
vi.mock("@/components/command-palette", () => ({ CommandPalette: () => null }))
vi.mock("../app-toolbar-provisioning", () => ({ ProvisioningBadge: () => null }))
vi.mock("@/components/ui/wifi", () => ({ WifiIcon: () => null }))

import { TooltipProvider } from "@/components/ui/tooltip"
import { AppToolbar } from "../app-toolbar"

// The title lives in the toolbar's left-hand breadcrumb region. Scope the
// assertions to that <header> so a page name appearing anywhere else on the
// screen can't accidentally satisfy them.
function renderToolbarAt(route: string, tab: string | null = null) {
  pathname = route
  settingsTab = tab
  const { container } = render(
    <TooltipProvider>
      <AppToolbar />
    </TooltipProvider>,
  )
  const header = container.querySelector("header")
  if (!header) throw new Error("toolbar header not rendered")
  return header
}

describe("AppToolbar — the top bar names the area (Harbor 2, #3350)", () => {
  beforeEach(() => cleanup())

  // The left of the top bar is the area's tile and name; the page's own
  // header (SubBar) joins it through a portal and does not repeat the name.
  it.each([
    ["/", "Dashboard"],
    ["/crews", "Crews"],
    ["/skills", "Skills"],
    ["/credentials", "Vault"],
    ["/settings", "Settings"],
    ["/issues", "Issues"],
    ["/inbox", "Inbox"],
    ["/routines", "Routines"],
    ["/integrations", "Integrations"],
    ["/admin", "Admin"],
    ["/activity", "Activity"],
  ])("%s names the area %s", (route, area) => {
    const header = renderToolbarAt(route)
    expect(header.firstElementChild).toHaveTextContent(new RegExp(`^${area}$`))
    expect(header.querySelector(".area-tile")).not.toBeNull()
  })

  it("falls back to Crewship where no area matches", () => {
    expect(renderToolbarAt("/somewhere-else").firstElementChild).toHaveTextContent(/^Crewship$/)
  })

  it("keeps naming Settings, not its section, when a section is selected", () => {
    const header = renderToolbarAt("/settings", "audit")
    expect(header.firstElementChild).toHaveTextContent(/^Settings$/)
  })

  // Deep pages are the exception: their top-bar text is a *breadcrumb*, a
  // click-path back out of the detail view, not a restatement of the sub-bar.
  // Removing it would strand the user, so it stays.
  // Harbor 4: a chat names its area like every other page ("Chat", a link to
  // the first list); the chat page draws its own path after it (Agents ›
  // Scout), so the toolbar never prints the URL slug.
  it("names the Chat area on a chat route, as a link, and never the slug", () => {
    const header = renderToolbarAt("/chat/riley")
    expect(header).toHaveTextContent("Chat")
    expect(header).not.toHaveTextContent("riley")
    expect(header.querySelector("[data-slot=area-crumb-link]")?.getAttribute("href")).toBe("/chat")
  })

  // The toolbar used to carry a second breadcrumb branch, keyed on a
  // /crews/agents/<id> pathname, whose "Agents" crumb linked to /crews/agents
  // and whose crew crumb linked to /crews/<crewId>. Both are deleted routes.
  // Nothing routes to /crews/agents/<id> any more, so the branch only ever
  // rendered when the Go static handler fell a bad URL through to the SPA
  // root — putting an agent breadcrumb, and a fetch for it, above the
  // dashboard. Pin the absence: this is the shape a revert would take.
  // Assembled, not written out: dead-agent-routes.test.ts scans every .ts/.tsx
  // under app/ and components/, this file included, and a literal here would
  // report itself as a live link into the very family it is asserting against.
  const DEAD = ["/crews", "agents"].join("/")

  function deadHrefs(header: Element): string[] {
    return [...header.querySelectorAll("a")]
      .map((a) => a.getAttribute("href") ?? "")
      .filter((h) => h.startsWith(DEAD))
  }

  it("renders no breadcrumb into the deleted agents subtree", () => {
    const header = renderToolbarAt(`${DEAD}/ag_1`)
    expect(deadHrefs(header)).toEqual([])
    expect(header.firstElementChild).toHaveTextContent(/^Crews$/)
  })

  // Same guard, one level up: the index. Every route the toolbar can be
  // rendered at, and not one anchor pointing at the dead family.
  it.each(["/", "/crews", DEAD, "/chat/riley", "/settings", "/inbox"])(
    "%s links nowhere into the dead agents family",
    (route) => {
      expect(deadHrefs(renderToolbarAt(route))).toEqual([])
    },
  )
})
