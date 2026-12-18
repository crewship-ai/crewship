/**
 * Nav registration — PRD §9b.5.
 *
 * "The /pages surface belongs in Plan, after Routines — it is where a person goes to see
 * the state of their work, not a thing they build once." The position is the
 * assertion: Plan reads Dashboard · Inbox · Chat · Issues · Routines · Artifacts,
 * and an entry that drifts into Build or lands before Routines changes what
 * the group means.
 *
 * Chat sits third because it arrived on the chat-surface branch (#1975) while
 * this epic was in flight — it is next to Inbox, both being "someone is
 * waiting on a reply". It is listed here rather than matched loosely because
 * the whole point of this assertion is that the group is exact: a test that
 * only checked "Artifacts comes after Routines" would not notice an entry landing
 * in the wrong group entirely, which is the drift it was written to catch.
 *
 * The icon comes from `CONCEPT_ICON`, pinned by
 * `lib/__tests__/concept-icons.test.ts` — the rail is the definition and every
 * other surface reads it rather than choosing again from memory.
 */
import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, cleanup, within } from "@testing-library/react"

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn() }),
  usePathname: () => "/pages",
  useSearchParams: () => new URLSearchParams(),
}))
vi.mock("@/hooks/use-workspace", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-workspace")>(),
  useWorkspace: () => ({ workspaceId: "ws-test" }),
}))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: "OWNER" }) }))
vi.mock("@/hooks/use-inbox", () => ({ useInboxUnreadCount: () => 0 }))
vi.mock("@/hooks/use-inbox-badge", () => ({ useInboxBadge: () => { const count = 0; return { count, tone: "active", label: `${count} unread` } } }))
vi.mock("@/components/layout/workspace-switcher", () => ({ WorkspaceSwitcher: () => null }))

import { AppSidebar, NAV_ICONS } from "@/components/layout/app-sidebar"
import { SidebarProvider } from "@/components/ui/sidebar"
import { CONCEPT_ICON } from "@/lib/concept-icons"

// Harbor 2 (#3350): Pages sits in the Work group, after Routines.
function planGroup(): HTMLElement {
  const label = screen.getByText("Work")
  const group = label.closest("[data-sidebar='group']") as HTMLElement | null
  if (!group) throw new Error("no Work group")
  return group
}

describe("Artifacts in the nav rail", () => {
  beforeEach(() => cleanup())

  it("registers Artifacts in Work, immediately after Routines", () => {
    render(
      <SidebarProvider>
        <AppSidebar />
      </SidebarProvider>,
    )
    const items = within(planGroup())
      .getAllByRole("link")
      .map((a) => a.textContent?.trim())
    // Calendar (F-01, #3413) follows Artifacts as the last Work row.
    expect(items).toEqual(["Issues", "Routines", "Artifacts", "Calendar"])
  })

  it("points it at /artifacts, never /pages", () => {
    render(
      <SidebarProvider>
        <AppSidebar />
      </SidebarProvider>,
    )
    const link = within(planGroup()).getByRole("link", { name: "Artifacts" })
    expect(link.getAttribute("href")).toBe("/artifacts")
  })

  it("takes its icon from CONCEPT_ICON, not from a second opinion", () => {
    expect(NAV_ICONS.pages).toBe(CONCEPT_ICON.pages)
    // And not the Dashboard's — two surfaces wearing one face is the drift
    // lib/concept-icons.ts exists to stop.
    expect(CONCEPT_ICON.pages).not.toBe(CONCEPT_ICON.dashboard)
  })
})
