import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

vi.mock("../../message-anchor-release", () => ({ MessageAnchorRelease: () => null }))
vi.mock("../../pin-to-top-spacer", () => ({ PinToTopSpacer: () => null }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, fallback: T) => useState<T>(fallback) }
})
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => null }))
vi.mock("../panel/tabs/work-tab", () => ({ V5WorkTab: () => null }))
vi.mock("../panel/tabs/memory-tab", () => ({ V5MemoryTab: () => null }))
vi.mock("../panel/tabs/files-tab", () => ({ V5FilesTab: () => null }))

import { SidebarSearch } from "@/components/layout/sidebar-kit"
import { V5Thread } from "../thread/v5-thread"
import { V5RightPanel } from "../panel/v5-right-panel"

/** A visible focus ring in --ring, the token every style (Quartz included) sets from its accent. */
const ringed = (cls: string, prefix: "focus-visible" | "focus-within") =>
  cls.includes(`${prefix}:ring-`) && /(^|\s)[a-z-]+:ring-ring(\/\d+)?(\s|$)/.test(cls)

describe("Chat v5 focus rings", () => {
  it("the session search field draws a ring while its input has focus", () => {
    render(<SidebarSearch value="" onValueChange={() => {}} aria-label="Search Scout’s sessions" />)
    const field = screen.getByRole("textbox", { name: "Search Scout’s sessions" }).parentElement!
    expect(ringed(field.className, "focus-within")).toBe(true)
    expect(field.className).toContain("focus-within:ring-[3px]")
  })

  it("the thread scroller draws an inset ring when it has keyboard focus", () => {
    render(<V5Thread sessionId="s1" turns={[]} turnKeys={[]} renderTurn={() => null} isStreaming={false} pinNonce={0} pinTurnId={null} />)
    const scroller = screen.getByTestId("v5-thread").firstElementChild as HTMLElement
    expect(ringed(scroller.className, "focus-visible")).toBe(true)
    expect(scroller.className).toContain("focus-visible:ring-inset")
  })

  it("the panel resize handle draws a ring, not only its 1 px line", () => {
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 1440 })
    render(<V5RightPanel sessionId="s1" agentId="a1" agentName="Scout" crewName="Crew" executionProfile="trusted" open onOpenChange={vi.fn()}
      activeTab="artifacts" onTabChange={vi.fn()} openDocument={null} onCloseDocument={vi.fn()} onAddFileToMessage={vi.fn()} runActive={false} />)
    const handle = screen.getByRole("separator", { name: "Resize side panel" })
    expect(handle.tabIndex).toBe(0)
    expect(ringed(handle.className, "focus-visible")).toBe(true)
  })
})
