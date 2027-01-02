import { readFileSync } from "node:fs"
import path from "node:path"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { DashboardCollection } from "@/lib/pages/artifact-dashboard"

const state = vi.hoisted(() => ({ data: {} as object, file: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => state.data }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-proposals", () => ({ useArtifactProposals: () => null }))
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...await original<object>(), fetchArtifactFile: state.file }))

import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"

const collection = (name: string, documents: Record<string, Record<string, unknown>>): DashboardCollection => ({
  collection: name, code_version: 3,
  documents: Object.entries(documents).map(([id, value]) => ({ id, version: 1, value, updated_at: "2026-12-01T00:00:00Z", source_label: "Agent", source_kind: "agent" })),
})
const attached = (name: string, media_type: string, inline: boolean, digit = "a") => ({ path: name, sha256: digit.repeat(64), size: 2048, media_type, inline })
const FILES = [attached("photos/house.jpg", "image/jpeg", true), attached("photos/line.webp", "image/webp", true, "b"), attached("docs/plan.pdf", "application/pdf", true, "c"), attached("page.html", "text/html", false, "d"), attached("fake.png", "image/svg+xml", false, "e")]
const ready = (...collections: DashboardCollection[]) => { state.data = { collections, pending: false } }

function open(files: { path: string; content: string }[], screenId = "") {
  const onScreen = vi.fn(), client = new QueryClient()
  const tree = (shown: typeof files) => {
    const sources = shown.map(file => ({ ...file, media_type: "application/json" }))
    return <QueryClientProvider client={client}>
      <AppKitView check={checkApp(sources)} pageId="p1" files={sources} screen={screenId} onScreen={onScreen} source={{ workspaceId: "w", slug: "@p1", version: 3, files: FILES }} />
    </QueryClientProvider>
  }
  return { ...render(tree(files)), tree, onScreen }
}
const app = (blocks: unknown[], more: object = {}) => [
  { path: "app.json", content: JSON.stringify({ schema_version: 1, title: "T", screens: [{ id: "s", title: "S", blocks }], ...more }) },
  { path: "dashboard.json", content: `{"schema_version":1,"collections":["rows"]}` },
]
const example = ["app.json", "dashboard.json"].map(name => ({ path: name, content: readFileSync(path.join(process.cwd(), "internal/artifacts/appkit/testdata/v1/every-block", name), "utf8") }))

beforeEach(() => {
  ready()
  state.file.mockResolvedValue(new ArrayBuffer(4))
  // The one of the test environment never reports anything as visible; without it everything loads at once.
  vi.stubGlobal("IntersectionObserver", undefined)
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:picture"), revokeObjectURL: vi.fn() }))
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); state.file.mockReset() })

describe("the saved example with every block", () => {
  beforeEach(() => ready(
    collection("totals", { year: { area: 1250, change: 50, plan: 2000, on_time: 0.15 } }),
    collection("months", { a: { order: 1, month: "Jan", plan: 10, real: 12, cost: 3 }, b: { order: 2, month: "Feb", plan: 11, real: null, cost: 4 } }),
    collection("visits", { v: { house: "Lake", day: "2026-03-01", when: "2026-03-01T09:30:00Z", people: 4, done: 0.5 } }),
    collection("projects", { p: { photo: "photos/house.jpg", photo_alt: "Lake house", name: "Lake", place: "Lipno", note: "Done", phase: "Finished", health: "ok" } }),
  ))
  it("draws the first screen", async () => {
    const { container, onScreen } = open(example)
    expect(container.querySelector("[data-app-broken]")).toBeNull()
    expect(screen.getByRole("heading", { name: "Finished houses" })).toBeInTheDocument()
    expect(within(screen.getByRole("region", { name: "On time" })).getByText(/^15\s?%$/)).toBeInTheDocument()
    expect(await screen.findByRole("img", { name: /^Bar chart in h: 2 series/ })).toBeInTheDocument()
    expect(await screen.findByRole("img", { name: /^Line chart/ })).toBeInTheDocument()
    // Markup in a paragraph is words.
    expect(container.querySelector(".app-prose b")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Gallery" }))
    expect(onScreen).toHaveBeenCalledWith("gallery")
  })
  it("draws pictures, cards and files of the second screen", async () => {
    const { container } = open(example, "gallery")
    expect(container.querySelector("[data-app-broken]")).toBeNull()
    expect((await screen.findAllByRole("img", { name: /house/ })).length).toBeGreaterThan(0)
    expect(screen.getByText("Finished").closest("[data-state]")).toHaveAttribute("data-state", "ok")
    expect(screen.getByRole("button", { name: /Building plan/ })).toHaveTextContent("Open")
  })
})

describe("content that is not to be trusted", () => {
  const BAD = `"><img src=x onerror=alert(1)><script>alert(1)</script><a href="javascript:alert(1)">x</a>`
  const source = { collection: "rows" }
  it("is only ever text, from app.json and from data", async () => {
    ready(collection("rows", { one: { bad: BAD, n: 1 } }))
    const { container } = open(app([
      { id: "a", type: "hero", title: BAD, subtitle: BAD, image: { file: "photos/house.jpg", alt: BAD } },
      { id: "b", type: "heading", text: BAD, level: 1 },
      { id: "c", type: "text", content: [{ paragraph: BAD }, { list: [BAD] }] },
      { id: "d", type: "metric", label: BAD.slice(0, 80), unit: "<b>x</b>", source: { ...source, document: "one" }, fields: { value: "bad" } },
      { id: "e", type: "chart", kind: "bar", title: BAD, source, label: "bad", series: [{ field: "n", name: "<img src=x>" }] },
      { id: "f", type: "table", title: BAD, source, columns: [{ field: "bad", label: "<img src=x>", format: "datetime" }] },
      { id: "g", type: "cards", title: BAD, source, fields: { title: "bad", subtitle: "bad", text: "bad", image: "bad", image_alt: "bad", status: "bad", state: "bad" } },
      { id: "h", type: "gallery", title: BAD, source, fields: { image: "bad", alt: "bad", caption: "bad" } },
      { id: "i", type: "file", file: "page.html", title: BAD, description: BAD },
      { id: "j", type: "section", title: BAD, blocks: [{ id: "k", type: "tabs", tabs: [{ id: "l", title: "<img src=x>", blocks: [{ id: "m", type: "heading", text: BAD, level: 3 }] }, { id: "n", title: "N", blocks: [{ id: "o", type: "heading", text: "o", level: 3 }] }] }] },
    ]))
    await screen.findByRole("img", { name: /^Bar chart/ })
    await waitFor(() => expect(container.querySelector("img")).not.toBeNull())
    expect(container.querySelector("[data-app-broken]")).toBeNull()
    expect(container.querySelector("script, a, iframe, [onerror], [href]")).toBeNull()
    expect([...container.querySelectorAll("img")].map(image => image.getAttribute("src"))).toEqual(["blob:picture"])
  })

  it("never asks for a picture that is not a verified picture of this version", async () => {
    const paths = ["https://example.com/a.png", "//example.com/a.png", "../photos/house.jpg", "/photos/house.jpg", "data:image/png;base64,AA", "photos/other.jpg", "fake.png", "page.html", "", 7, { path: "photos/house.jpg" }, null]
    ready(collection("rows", Object.fromEntries(paths.map((photo, index) => [`r${index}`, { photo, alt: "Photo" }]))))
    const { container } = open(app([{ id: "g", type: "gallery", source, fields: { image: "photo", alt: "alt" } }]))
    expect(container.querySelectorAll("[data-state=missing]")).toHaveLength(paths.length)
    expect(container.querySelector("img")).toBeNull()
    expect(state.file).not.toHaveBeenCalled()
  })

  it("downloads HTML and never opens it", async () => {
    open(app([{ id: "f", type: "file", file: "page.html", title: "Page" }]))
    const button = screen.getByRole("button", { name: /Page/ })
    expect(button).toHaveTextContent("Download")
    fireEvent.click(button)
    await waitFor(() => expect(HTMLAnchorElement.prototype.click).toHaveBeenCalled())
    expect((vi.mocked(URL.createObjectURL).mock.calls[0][0] as Blob).type).toBe("application/octet-stream")
    expect(screen.queryByRole("dialog")).toBeNull()
  })
})

it("opens a PDF under the title of its block and in the language of the App", async () => {
  // The preview itself never finishes loading here; the window around it is what this is about.
  vi.stubGlobal("fetch", vi.fn(() => new Promise(() => {})))
  open(app([{ id: "f", type: "file", file: "docs/plan.pdf", title: "Cenová nabídka" }], { lang: "cs" }))
  fireEvent.click(screen.getByRole("button", { name: /Cenová nabídka/ }))
  const dialog = await screen.findByRole("dialog", { name: "Cenová nabídka" })
  expect(within(dialog).getByRole("button", { name: "Stáhnout" }).closest("[lang]")).toHaveAttribute("lang", "cs")
  expect(dialog.textContent).not.toMatch(/version|plan\.pdf|Download/)
  fireEvent.click(within(dialog).getByRole("button", { name: "Zavřít" }))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
})

describe("a picture over the whole screen", () => {
  const source = { collection: "rows" }, gallery = { id: "g", type: "gallery", source, fields: { image: "photo", alt: "alt", caption: "caption" } }
  const row = (photo: string, alt: string, caption?: string) => ({ photo, alt, ...(caption && { caption }) })
  const enlarge = (name: string) => screen.findByRole("button", { name: `Enlarge: ${name}` })

  it("moves between the pictures of the block and gives the focus back", async () => {
    ready(collection("rows", { a: row("photos/house.jpg", "House", "The house"), b: row("photos/other.jpg", "Lost"), c: row("photos/line.webp", "Line") }))
    open(app([gallery]))
    const button = await enlarge("House")
    fireEvent.click(button)
    const dialog = await screen.findByRole("dialog", { name: "The house" })
    // The one that is not attached is not among them.
    expect(within(dialog).getByRole("status")).toHaveTextContent("1 of 2")
    fireEvent.click(within(dialog).getByRole("button", { name: "Previous picture" }))
    fireEvent.click(within(dialog).getByRole("button", { name: "Next picture" }))
    expect(screen.getByRole("dialog", { name: "Line" })).toHaveTextContent("2 of 2")
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "ArrowLeft" })
    expect(screen.getByRole("dialog", { name: "The house" })).toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    await waitFor(() => expect(button).toHaveFocus())
  })

  it("stays on its picture when new data puts another one before it", async () => {
    ready(collection("rows", { b: row("photos/house.jpg", "House") }))
    const files = app([gallery]), { rerender, tree } = open(files)
    fireEvent.click(await enlarge("House"))
    expect(within(await screen.findByRole("dialog")).queryByRole("status")).toBeNull()
    ready(collection("rows", { a: row("photos/line.webp", "Line"), b: row("photos/house.jpg", "House") }))
    rerender(tree(files))
    expect(screen.getByRole("dialog", { name: "House" })).toHaveTextContent("2 of 2")
    ready(collection("rows", { a: row("photos/line.webp", "Line") }))
    rerender(tree(files))
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  })

  it("shows a picture at its own size, in the language of the App", async () => {
    open(app([{ id: "h", type: "hero", title: "H", image: { file: "photos/house.jpg", alt: "Dům" } }], { lang: "cs" }))
    fireEvent.click(await screen.findByRole("button", { name: "Zvětšit: Dům" }))
    fireEvent.click(await screen.findByRole("button", { name: "Skutečná velikost" }))
    expect(screen.getByRole("group", { name: "Dům" })).toHaveAttribute("data-full")
    fireEvent.click(screen.getByRole("button", { name: "Zavřít" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  })

  it("has no button for a picture that says nothing", async () => {
    const { container } = open(app([{ id: "h", type: "hero", title: "H", image: { file: "photos/house.jpg", alt: "", decorative: true } }]))
    await waitFor(() => expect(container.querySelector("img")).not.toBeNull())
    expect(screen.queryByRole("button")).toBeNull()
  })
})

it("shows the logo of the App on an App with one screen, and only an attached picture", async () => {
  const heading = [{ id: "h", type: "heading", text: "Text", level: 1 }]
  const first = open(app(heading, { logo: { file: "photos/house.jpg", alt: "Lake Gardens" } }))
  expect(await screen.findByRole("img", { name: "Lake Gardens" })).toHaveAttribute("src", "blob:picture")
  expect(screen.queryByRole("navigation")).toBeNull()
  first.unmount()
  open(app(heading, { logo: { file: "fake.png", alt: "Lake Gardens" } }))
  expect(screen.getByText("Lake Gardens (picture not available)")).toBeInTheDocument()
  expect(screen.queryByRole("img")).toBeNull()
})

it("opens a tab that exists when a new version drops the open one", () => {
  const tabs = (...ids: string[]) => app([{ id: "t", type: "tabs", tabs: ids.map(id => ({ id, title: id, blocks: [{ id: `h-${id}`, type: "heading", text: `Text ${id}`, level: 2 }] })) }])
  const { rerender, tree } = open(tabs("a", "b"))
  rerender(tree(tabs("c", "d")))
  expect(screen.getByRole("heading", { name: "Text c" })).toBeInTheDocument()
})

it("speaks the language of the App, and English when it names none", async () => {
  ready(collection("rows", { a: { name: "A", n: 1250.5, plan: 2000 }, b: { name: "B", n: 3 } }))
  const blocks = [
    { id: "m", type: "metric", label: "M", source: { collection: "rows", document: "a" }, fields: { value: "n", target: "plan" } },
    { id: "c", type: "chart", kind: "line", title: "C", source: { collection: "rows" }, label: "name", series: [{ field: "n", name: "N" }, { field: "plan", name: "P" }] },
    { id: "t", type: "table", title: "T", source: { collection: "rows", limit: 1 }, columns: [{ field: "name", label: "Name" }] },
    { id: "f", type: "file", file: "docs/plan.pdf", title: "F" }]
  const { container } = open(app(blocks, { lang: "cs" }))
  expect(container.querySelector(".app-kit")).toHaveAttribute("lang", "cs")
  expect(await screen.findByRole("img", { name: /^Čárový graf\. Řady: N, P\./ })).toBeInTheDocument()
  expect(container.textContent).toMatch(/1\s250,5.*cíl 2\s000.*1 z 2.*Otevřít/)
  // The first series has the App's own colour, and a value that is missing is not a point.
  expect(container.querySelector('[data-app-point="N"]')).toHaveAttribute("fill", "var(--chart-1)")
  expect(container.querySelectorAll('[data-app-point="P"]')).toHaveLength(1)
  expect(container.querySelectorAll("[data-app-axis]").length).toBeGreaterThan(2)
  // Hiding a series leaves the colour of the others.
  fireEvent.click(screen.getByRole("button", { name: "N" }))
  expect(container.querySelector('[data-app-point="N"]')).toBeNull()
  expect(container.querySelector('[data-app-point="P"]')).toHaveAttribute("fill", "var(--chart-2)")
  expect(screen.getByRole("button", { name: "P" })).toBeDisabled()
  cleanup()
  expect(open(app(blocks)).container.querySelector(".app-kit")).toHaveAttribute("lang", "en")
  expect(screen.getByText("1 of 2")).toBeInTheDocument()
})

describe("what is missing", () => {
  const table = { id: "t", type: "table", title: "Deals", source: { collection: "rows", sort: "-amount", limit: 2 }, columns: [{ field: "name", label: "Name" }, { field: "amount", label: "Amount", format: "number" }] }
  it("counts only the rows this reader was given and says how many are shown", () => {
    ready(collection("rows", { a: { name: "A", amount: 1 }, b: { name: "B", amount: 3 }, c: { name: "C" } }))
    const { container } = open(app([table]))
    expect(screen.getByText("2 of 3")).toBeInTheDocument()
    expect([...container.querySelectorAll("tbody tr")].map(row => row.textContent)).toEqual(["B3", "A1"])
  })
  it("keeps blocks without data when the data cannot be read", () => {
    state.data = { collections: undefined, pending: false }
    open(app([table, { id: "h", type: "heading", text: "Still here", level: 1 }]))
    expect(screen.getByText("This data is not available.")).toBeInTheDocument()
    expect(screen.getByRole("heading", { name: "Still here" })).toBeInTheDocument()
  })
  it("puts a note in the place of a block that does not pass", () => {
    const { container } = open(app([{ id: "x", type: "iframe" }, { id: "h", type: "heading", text: "Still here", level: 1 }]))
    expect(container.querySelectorAll("[data-app-broken]")).toHaveLength(1)
    expect(screen.getByRole("heading", { name: "Still here" })).toBeInTheDocument()
  })
  it("refuses a later format and an invalid file in words", () => {
    open([{ path: "app.json", content: `{"schema_version":2}` }])
    expect(screen.getByRole("alert")).toHaveTextContent("needs a newer Crewship")
    cleanup()
    open([{ path: "app.json", content: "{" }])
    expect(screen.getByRole("alert")).toHaveTextContent("cannot be shown")
  })
})

it("explains a block from a button beside its title", () => {
  ready(collection("rows", { a: { n: 4 } }))
  open(app([
    { id: "m", type: "metric", label: "Open jobs", info: "Counted every morning.", source: { collection: "rows", document: "a" }, fields: { value: "n" } },
    { id: "x", type: "section", title: "Plain", blocks: [{ id: "h", type: "heading", level: 2, text: "A" }] },
  ]))
  expect(screen.queryByRole("button", { name: "About: Plain" })).toBeNull()
  expect(screen.queryByText("Counted every morning.")).toBeNull()
  const button = screen.getByRole("button", { name: "About: Open jobs" })
  fireEvent.click(button)
  expect(screen.getByRole("status")).toHaveTextContent("Counted every morning.")
  fireEvent.keyDown(button, { key: "Escape" })
  expect(screen.queryByText("Counted every morning.")).toBeNull()
  fireEvent.click(button)
  fireEvent.pointerDown(document.body)
  expect(button).toHaveAttribute("aria-expanded", "false")
})
