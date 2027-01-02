/**
 * One page's panel grid — PRD §9 (rendering) and §9b.3 (empty states).
 *
 * Two of these assertions exist because the bug they catch looks like a
 * styling nit and is not:
 *
 *  · `col-span-${n}` built as a template literal is invisible to Tailwind's
 *    scanner, and the page ships with every panel full width. The classes are
 *    a literal map for that reason, and this pins it.
 *
 *  · A bare `col-span-8` in a `grid-cols-1` mobile grid does not clamp — it
 *    creates seven implicit columns and the page scrolls sideways. The span
 *    class is therefore `md:`-prefixed, which is also what "single column
 *    below the tablet breakpoint" means.
 */
import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, cleanup } from "@testing-library/react"

import { PageView, spanClass } from "@/components/features/pages/page-view"
import { EM_DASH } from "@/components/features/pages/panels/freshness"
import { toPageView, type WirePage } from "@/hooks/use-pages"

const NOW = new Date("2026-08-12T12:00:00Z")

const WIRE: WirePage = {
  id: "cpage1",
  slug: "fleet-201",
  name: "Flotila .201",
  owner: "crew/lookout",
  panels: [
    {
      id: "sluzby",
      schema: "status.v1",
      title: "Jede to?",
      owner: "crew/lookout",
      sla_seconds: 30,
      span: 8,
      state: "fresh",
      data: { items: [{ name: "api", state: "ok", label: "200 OK" }] },
      provenance: {
        producer: "script/watch-services.sh",
        run_id: "crun1",
        produced_at: "2026-08-12T11:59:40Z",
      },
    },
    {
      id: "uptime",
      schema: "metric.v1",
      title: "Uptime",
      sla_seconds: 60,
      span: 4,
      state: "never_produced",
    },
  ],
}

function renderPage(over: Partial<React.ComponentProps<typeof PageView>> = {}) {
  const onBack = vi.fn()
  const result = render(
    <PageView
      page={toPageView(WIRE)}
      slug="fleet-201"
      loading={false}
      error={null}
      notFound={false}
      onBack={onBack}
      now={NOW}
      {...over}
    />,
  )
  return { ...result, onBack }
}

describe("spanClass", () => {
  it("maps every legal span to a static, md-prefixed class", () => {
    for (let n = 1; n <= 12; n += 1) {
      expect(spanClass(n)).toBe(`md:col-span-${n}`)
    }
  })

  it("falls back to full width for anything the spec did not fix", () => {
    // internal/pages/spec.go defaults a missing span to 12; a zero-width panel
    // would be a panel that renders as nothing.
    expect(spanClass(undefined)).toBe("md:col-span-12")
    expect(spanClass(0)).toBe("md:col-span-12")
    expect(spanClass(99)).toBe("md:col-span-12")
    expect(spanClass(-3)).toBe("md:col-span-1")
  })
})

describe("PageView", () => {
  beforeEach(() => cleanup())

  it("lays the panels out on a 12-column grid, one column below tablet", () => {
    const { container } = renderPage()
    const grid = container.querySelector("[data-slot='panel-grid']")!
    expect(grid.className).toContain("grid-cols-1")
    expect(grid.className).toContain("md:grid-cols-12")
  })

  it("drives each cell's width from the spec's span", () => {
    const { container } = renderPage()
    const cells = Array.from(container.querySelectorAll("[data-slot='panel-cell']"))
    expect(cells).toHaveLength(2)
    expect(cells[0].className).toContain("md:col-span-8")
    expect(cells[1].className).toContain("md:col-span-4")
    // Never a bare col-span — that does not clamp in the one-track mobile grid.
    expect(cells[0].className).not.toMatch(/(^|\s)col-span-/)
  })

  it("makes each cell a named container, so a panel reflows on ITS width", () => {
    // §9: container queries for in-panel reflow. The panels' own `@md/panel:`
    // rules resolve against this, which is how a span-4 table collapses to a
    // card list while the span-12 one beside it keeps its table.
    const { container } = renderPage()
    for (const cell of container.querySelectorAll("[data-slot='panel-cell']")) {
      expect(cell.className).toContain("@container/panel")
      expect(cell.className).toContain("min-w-0")
    }
  })

  it("dispatches each panel through the registry", () => {
    renderPage()
    // status.v1 rendered its item, metric.v1 with no payload rendered the
    // em dash plus the sentence that says how to make data arrive (§9b.3).
    expect(screen.getByText("api")).toBeTruthy()
    expect(screen.getByText(EM_DASH)).toBeTruthy()
    expect(screen.getByText(/crewship page set/i)).toBeTruthy()
  })

  it("carries the server-attached provenance into the panel footer (§4.5)", () => {
    renderPage()
    expect(screen.getByText("script/watch-services.sh")).toBeTruthy()
    expect(screen.getByText("crun1")).toBeTruthy()
  })

  it("names the page, its panel count and its owner", () => {
    renderPage()
    expect(screen.getAllByText("Flotila .201").length).toBeGreaterThan(0)
    expect(screen.getByText(/2 panels/)).toBeTruthy()
    expect(screen.getByText("lookout")).toBeTruthy()
  })

  it("goes back to the index", () => {
    const { onBack } = renderPage()
    fireEvent.click(screen.getByRole("button", { name: /back to pages/i }))
    expect(onBack).toHaveBeenCalled()
  })

  it("tells a slug that names nothing apart from a page with no panels", () => {
    renderPage({ page: null, notFound: true })
    expect(screen.getByText(/No page is addressed/)).toBeTruthy()
    expect(screen.getByText(/crewship page list/)).toBeTruthy()

    cleanup()
    renderPage({ page: toPageView({ ...WIRE, panels: [] }) })
    expect(screen.getByText("Nothing here yet")).toBeTruthy()
  })

  it("tells who may edit an empty App how to fill it, and a reader only that nothing is there", () => {
    const page = toPageView({ ...WIRE, panels: [] })
    renderPage({ page, mayEdit: true })
    expect(screen.getByText("This App is empty")).toBeTruthy()
    expect(screen.getByText("Ask an agent in chat to fill it, or start a new App from a template.")).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/panel|crewship page/i)

    cleanup()
    renderPage({ page })
    expect(screen.getByText("Nothing here yet")).toBeTruthy()
    expect(screen.queryByText(/agent|template/i)).toBeNull()
    expect(document.body.textContent).not.toMatch(/panel|crewship page/i)
  })

  it("shows the failure rather than an empty grid", () => {
    renderPage({ page: null, error: "page: 500" })
    expect(screen.getByText("page: 500")).toBeTruthy()
  })

  it("skeletons the grid while the first load is in flight", () => {
    const { container } = renderPage({ page: null, loading: true })
    expect(container.querySelectorAll("[data-slot='skeleton']").length).toBe(3)
  })
})

// Inside the Artifacts frame the frame names the artifact, its owner and the
// way back; the view draws no second breadcrumb, no `@id` and no owner reference.
describe("PageView hosted in the Artifacts frame", () => {
  beforeEach(cleanup)

  it("draws no breadcrumb bar, back link, slug or owner reference", () => {
    const owned = toPageView({ ...WIRE, owner: "user/fixture-human", panels: (WIRE.panels as Exclude<WirePage["panels"], number | null | undefined>).map(panel => ({ ...panel, state: "fresh" as const })) })
    renderPage({ page: owned, slug: "@cpage1", hosted: true, backLabel: "All artifacts" })
    expect(screen.queryByRole("button", { name: /All artifacts/ })).toBeNull()
    expect(screen.queryByText("@cpage1")).toBeNull()
    expect(screen.queryByText("fixture-human")).toBeNull()
    expect(screen.queryByTestId("page-owner-link")).toBeNull()
    // The page's own content still renders.
    expect(screen.getAllByText("Jede to?").length).toBeGreaterThan(0)
  })

  it("keeps naming who has never pushed", () => {
    const waiting = toPageView({ ...WIRE, panels: (WIRE.panels as Exclude<WirePage["panels"], number | null | undefined>).map(panel => panel.id === "uptime" ? { ...panel, producer: "routine/uptime-sweep" } : panel) })
    renderPage({ page: waiting, hosted: true })
    expect(screen.queryByRole("button", { name: /Back to pages/ })).toBeNull()
    expect(screen.getByTestId("page-silent-producers")).toBeTruthy()
  })

  it("leaves the name to the path: the heading is for assistive technology only, with no avatar (Harbor 4, rule 1)", () => {
    renderPage({ hosted: true })
    const heading = screen.getByRole("heading", { level: 1 })
    expect(heading.className).toContain("sr-only")
    cleanup()
    renderPage()
    expect(screen.getByRole("heading", { level: 1 }).className).not.toContain("sr-only")
  })

  const stale = () => {
    const [status, metric] = WIRE.panels as Exclude<WirePage["panels"], number | null | undefined>
    const old = { state: "stale", provenance: { producer: "routine/sample", run_id: "crun9", produced_at: "2026-08-09T10:00:00Z" } } as const
    return toPageView({ ...WIRE, state: "stale", panels: [{ ...status, ...old }, { ...metric, ...old, data: { value: 42, unit: "MB" } }] } as WirePage)
  }

  it("leaves the state to the frame's header and shows each panel's age once", () => {
    const { container } = renderPage({ page: stale(), hosted: true })
    // Said to a screen reader on each panel, never drawn.
    for (const word of screen.getAllByText("stale", { exact: false })) expect(word.className).toContain("sr-only")
    for (const panel of container.querySelectorAll("[data-slot=panel]")) expect(panel.textContent?.match(/3 d 2 h old/g)).toHaveLength(1)
    expect(container.querySelector("div[data-slot=panel]")).toBeNull()
  })

  it("keeps old values in full colour, and fades them only on a card", () => {
    const { container } = renderPage({ page: stale(), hosted: true })
    expect(container.querySelectorAll("[data-basis=measured]").length).toBeGreaterThan(0)
    expect(container.querySelector(".opacity-60")).toBeNull()
    cleanup()
    expect(renderPage({ page: stale() }).container.querySelector(".opacity-60")).not.toBeNull()
  })

  it("keeps the producer and its run one press away", () => {
    const { container } = renderPage({ page: stale(), hosted: true })
    const source = container.querySelector("details[data-slot=panel-provenance]") as HTMLDetailsElement
    expect(source.open).toBe(false)
    expect(source.querySelector("p")?.textContent).toBe("routine/samplecrun9")
  })

  it("keeps the badge of a row that is not fine", () => {
    const [status] = WIRE.panels as Exclude<WirePage["panels"], number | null | undefined>
    renderPage({ hosted: true, page: toPageView({ ...WIRE, panels: [{ ...status, data: { items: [{ name: "api", state: "ok", label: "200" }, { name: "db", state: "critical", label: "down" }] } }] } as WirePage) })
    expect(screen.getByText("ok").className).toContain("sr-only")
    expect(screen.getByText("critical").className).not.toContain("sr-only")
  })

  it("draws the same panels as cards, with their state, outside the frame", () => {
    const { container } = renderPage({ page: stale() })
    expect(container.querySelectorAll("div[data-slot=panel]")).toHaveLength(2)
    expect(screen.getAllByText("stale")).toHaveLength(2)
  })

  it("still draws the breadcrumb on its own", () => {
    renderPage()
    expect(screen.getByRole("button", { name: /Back to pages/ })).toBeTruthy()
    expect(screen.getByText("fleet-201", { selector: ".type-page-stamp" })).toBeTruthy()
  })
})
