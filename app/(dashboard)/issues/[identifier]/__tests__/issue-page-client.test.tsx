import type { ReactNode } from "react"
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, waitFor } from "@testing-library/react"

// Mock next/navigation. useParams() deliberately returns the static-export
// "_" placeholder — the regression is that the page must NOT use it and
// must read the identifier from window.location.pathname instead.
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  useParams: () => ({ identifier: "_" }),
  usePathname: () => (typeof window !== "undefined" ? window.location.pathname : "/"),
  // The page reads ?from= to send the back arrow where the reader came from.
  useSearchParams: () =>
    new URLSearchParams(typeof window !== "undefined" ? window.location.search : ""),
}))

vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "ws-test", loading: false }),
}))
vi.mock("@/hooks/use-auth", () => ({
  useSession: () => ({ data: { user: { name: "Demo", email: "d@e.f" } } }),
}))
vi.mock("@/hooks/use-realtime", () => ({
  useRealtimeEvent: () => {},
}))
vi.mock("@/hooks/use-pipelines", () => ({
  usePipelines: () => ({ pipelines: [], loading: false, refetch: vi.fn() }),
}))

// Stub the heavy children so the test stays about data-fetch wiring.
vi.mock("@/components/features/issues/tiptap-editor", () => ({
  TiptapEditor: () => <div data-testid="tiptap" />,
}))
vi.mock("@/components/features/activity/run-activity-timeline", () => ({
  RunActivityTimeline: () => <div data-testid="run-timeline" />,
  RUN_WORK_ENTRY_TYPES: ["exec"],
}))
vi.mock("@/components/features/issues/markdown-content", () => ({
  MarkdownContent: ({ children }: { children: string }) => <div>{children}</div>,
}))
vi.mock("@/lib/agent-avatar", () => ({
  getAgentAvatarUrl: () => "",
  // useAvatarStylesVersion subscribes to lazy style loads; the mock is a
  // static no-op store so the hook renders without the real module.
  subscribeAvatarStyles: () => () => {},
  avatarStylesVersion: () => 0,
}))
// Tooltip needs a TooltipProvider ancestor the real app supplies higher up;
// stub it to passthroughs so the header renders in isolation.
vi.mock("@/components/ui/tooltip", () => ({
  Tooltip: ({ children }: { children: ReactNode }) => <>{children}</>,
  TooltipTrigger: ({ children }: { children: ReactNode }) => <>{children}</>,
  TooltipContent: () => null,
}))

import { IssuePageClient } from "../issue-page-client"

const ISSUE = {
  id: "iss-1",
  identifier: "OPS-4",
  title: "Fetch current weather data from wttr.in",
  description: "",
  status: "BACKLOG",
  crew_id: "crew-ops",
  crew_name: "Ops",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  labels: [],
}

describe("<IssuePageClient> — identifier resolution (static-export regression)", () => {
  beforeEach(() => {
    Object.defineProperty(window, "location", {
      configurable: true,
      writable: true,
      value: { ...window.location, pathname: "/issues/OPS-4", href: "https://x/issues/OPS-4" },
    })

    global.fetch = vi.fn((url: string) => {
      const u = String(url)
      if (u.includes("/api/v1/issues/OPS-4")) {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(ISSUE) }) as unknown as Promise<Response>
      }
      if (u.includes("/api/v1/issues/_")) {
        // The bug path: must never be hit.
        return Promise.resolve({ ok: false, status: 404, json: () => Promise.resolve({}) }) as unknown as Promise<Response>
      }
      // comments / activity / relations / runs / subtasks / roster
      return Promise.resolve({ ok: true, json: () => Promise.resolve([]) }) as unknown as Promise<Response>
    }) as unknown as typeof fetch
  })

  afterEach(() => vi.restoreAllMocks())

  it("fetches the real issue (OPS-4 from the URL), not the '_' placeholder", async () => {
    render(<IssuePageClient />)

    // The issue loads and its title renders — proving the fetch used OPS-4.
    await waitFor(
      () => expect(screen.getAllByText(/Fetch current weather data/)[0]).toBeInTheDocument(),
      { timeout: 3000 },
    )

    const calledUrls = (global.fetch as unknown as { mock: { calls: unknown[][] } }).mock.calls.map(
      (c) => String(c[0]),
    )
    expect(calledUrls.some((u) => u.includes("/api/v1/issues/OPS-4"))).toBe(true)
    expect(calledUrls.some((u) => u.includes("/api/v1/issues/_"))).toBe(false)
  })

  it("renders the Harbor 2 issue page: session, Work & control and the cards", async () => {
    // Asserted at the route a link actually lands on: the main column with
    // the session block and the brief, the aside with Work & control and the
    // properties, and the figures band under Technical details.
    render(<IssuePageClient />)
    await waitFor(() => expect(screen.getAllByText(/Fetch current weather data/)[0]).toBeInTheDocument(), {
      timeout: 3000,
    })
    expect(screen.getByRole("region", { name: "Session" })).toBeInTheDocument()
    expect(screen.getByRole("region", { name: "Work & control" })).toBeInTheDocument()
    for (const heading of ["Brief", "Sub-issues", "Relations", "Timeline", "Properties", "Routine", "Project", "Labels"]) {
      expect(screen.getAllByText(heading).length).toBeGreaterThan(0)
    }
    expect(screen.getByText("Opened")).toBeInTheDocument()
  })

  it("keeps the editors on the deep link, not just in the centre pane", async () => {
    // The old /issues/<identifier> page could edit; a promotion that made it
    // read-only would look like a redesign and be a regression.
    render(<IssuePageClient />)
    await waitFor(() => expect(screen.getAllByText(/Fetch current weather data/)[0]).toBeInTheDocument(), {
      timeout: 3000,
    })
    for (const name of [
      /edit title/i,
      /change status/i,
      /change assignee/i,
      /change milestone/i,
      /add label/i,
      /add relation/i,
    ]) {
      expect(screen.getByRole("button", { name })).toBeInTheDocument()
    }
  })
})

describe("<IssuePageClient> — creator attribution", () => {
  // Object.defineProperty is not a Vitest mock — restoreAllMocks() won't
  // undo it, so capture the real descriptor and put it back after each
  // test to keep the override from leaking into other suites.
  const originalLocation = Object.getOwnPropertyDescriptor(window, "location")
  const setupFetch = (issue: Record<string, unknown>) => {
    Object.defineProperty(window, "location", {
      configurable: true,
      writable: true,
      value: { ...window.location, pathname: "/issues/OPS-4", href: "https://x/issues/OPS-4" },
    })
    global.fetch = vi.fn((url: string) => {
      const u = String(url)
      if (u.includes("/api/v1/issues/OPS-4")) {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(issue) }) as unknown as Promise<Response>
      }
      return Promise.resolve({ ok: true, json: () => Promise.resolve([]) }) as unknown as Promise<Response>
    }) as unknown as typeof fetch
  }

  afterEach(() => {
    vi.restoreAllMocks()
    if (originalLocation) Object.defineProperty(window, "location", originalLocation)
  })

  it("shows 'Created by' with an agent badge for an agent-created issue", async () => {
    setupFetch({
      ...ISSUE,
      created_by: { type: "agent", id: "agent-9", name: "Scout" },
      authored_via: "agent_tool_call",
    })
    render(<IssuePageClient />)
    await waitFor(() => expect(screen.getByTestId("issue-created-by")).toBeInTheDocument(), { timeout: 3000 })
    expect(screen.getByTestId("issue-created-by").textContent).toContain("Created by Scout")
    expect(screen.getByTestId("issue-creator-agent-badge")).toBeInTheDocument()
  })

  it("shows 'Created by' without an agent badge for a human-created issue", async () => {
    setupFetch({
      ...ISSUE,
      created_by: { type: "user", id: "user-1", name: "Pavel Srba" },
      authored_via: "user_api",
    })
    render(<IssuePageClient />)
    await waitFor(() => expect(screen.getByTestId("issue-created-by")).toBeInTheDocument(), { timeout: 3000 })
    expect(screen.getByTestId("issue-created-by").textContent).toContain("Created by Pavel Srba")
    expect(screen.queryByTestId("issue-creator-agent-badge")).not.toBeInTheDocument()
  })

  it("omits the creator line entirely on a legacy issue without created_by", async () => {
    setupFetch(ISSUE)
    render(<IssuePageClient />)
    await waitFor(() => expect(screen.getAllByText(/Fetch current weather data/)[0]).toBeInTheDocument(), { timeout: 3000 })
    expect(screen.queryByTestId("issue-created-by")).not.toBeInTheDocument()
  })
})
