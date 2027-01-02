/**
 * A typed artifact never shows the panels empty state (owner, 28 Oct): a
 * Dashboard opened as a Page read as an empty Page. The view
 * names where it is read instead.
 */
import { afterEach, describe, expect, it } from "vitest"
import { cleanup, render, screen } from "@testing-library/react"

import { PageView } from "@/components/features/pages/page-view"
import { toPageView } from "@/hooks/use-pages"

const NOW = new Date("2026-10-28T12:00:00Z")

function renderView(wire: Parameters<typeof toPageView>[0] & { slug: string }, over: Partial<React.ComponentProps<typeof PageView>> = {}) {
  return render(<PageView page={toPageView(wire)} slug={wire.slug} loading={false} error={null} notFound={false} onBack={() => {}} now={NOW} workspaceId="ws1" {...over} />)
}

afterEach(() => { cleanup() })

describe("PageView for a typed artifact", () => {
  it.each(["project", "dashboard", "slides", "word", "sheet"])("never says a %s is empty", (kind) => {
    renderView({ id: "p1", slug: "pipeline", name: "Sales pipeline", panels: [], artifact_kind: kind })
    expect(screen.queryByText(/This App is empty|Nothing here yet/)).toBeNull()
    expect(screen.getByText("Can't show this artifact here")).toBeTruthy()
  })

  it("trusts the kind the layout resolved when the detail read sent none", () => {
    renderView({ id: "p1", slug: "pipeline", name: "Sales pipeline", panels: [] }, { artifactKind: "dashboard" })
    expect(screen.queryByText(/This App is empty|Nothing here yet/)).toBeNull()
  })

  it("links every kind to the library detail", () => {
    renderView({ id: "p1", slug: "brief", name: "Partner brief", panels: [], artifact_kind: "word" })
    expect(screen.getByRole("link", { name: "Open in its viewer" }).getAttribute("href")).toBe("/artifacts?workspace_id=ws1&item=brief")
  })

  it("opens an @<id> reference at the library's ID address and never treats a slug as an ID", async () => {
    const { artifactReaderHref } = await import("../page-view")
    expect(artifactReaderHref("@p1", "ws1")).toBe("/artifacts/p1?workspace_id=ws1")
    expect(artifactReaderHref("brief", "ws1")).toBe("/artifacts?workspace_id=ws1&item=brief")
  })

  it("keeps the panels empty state for a legacy Page", () => {
    renderView({ id: "p1", slug: "fleet", name: "Fleet", panels: [] })
    expect(screen.getByText("Nothing here yet")).toBeTruthy()
  })
})
