import { cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import type { ReactNode } from "react"
import { afterEach, expect, it, vi } from "vitest"
import { KIND_ACCENT } from "../../new-artifact/artifact-kinds"
import { ArtifactRequestError } from "../client"
import { query, snapshot } from "./fixtures"

const h = vi.hoisted(() => ({ result: {} as Record<string, unknown>, calls: [] as unknown[][] }))
vi.mock("../use-artifact-project-data", () => ({
  useArtifactProjectsAvailable: () => true,
  useArtifactProjectMutations: () => ({ restore: {}, share: {}, comment: {} }),
  useArtifactProjectSnapshot: (...args: unknown[]) => { h.calls.push(args); return h.result },
}))

vi.mock("@/lib/local-draft-seal", () => ({
  createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
  forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))
vi.mock("../../viewer/artifact-dashboard-preview", () => ({ ArtifactDashboardPreview: () => <div>Bound dashboard</div> }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "owner" } } }) }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => ({ ready: false }) }))
import { ArtifactViewerPanel } from "../../viewer/artifact-viewer-panel"
import { ArtifactChatCard } from "../artifact-chat-card"
import { SheetPanelProvider } from "../../sheet/sheet-panel-context"
import { ArtifactViewerProvider, useArtifactViewer } from "../artifact-viewer-context"

afterEach(() => { cleanup(); h.calls = []; vi.unstubAllEnvs() })

function Target() {
  const viewer = useArtifactViewer()!
  return <output data-testid="target">{JSON.stringify(viewer.target)}</output>
}
const renderCard = (node: ReactNode) => render(<ArtifactViewerProvider workspaceId="ws-1">{node}<Target /></ArtifactViewerProvider>)

it("loads the live snapshot for the workspace and slug", () => {
  h.result = query({ data: snapshot() })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(h.calls[0]).toEqual(["ws-1", "onboarding"])
})

it("shows a draft project with its kind label and a version badge", () => {
  h.result = query({ data: snapshot() })
  renderCard(<ArtifactChatCard slug="onboarding" fallbackName="ignored" />)
  expect(screen.getByText("Onboarding flow")).toBeTruthy()
  expect(screen.getByText("v2").className).toContain("font-mono")
  expect(screen.getByTestId("artifact-card-kind").textContent).toBe("AppDraft")
  expect(screen.getByText("Draft")).toBeTruthy()
  expect(screen.queryByText(/^Shared/)).toBeNull()
})

it("shows Shared with its version when the latest version is the shared one", () => {
  h.result = query({ data: snapshot({ shared_version: 2 }) })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.getByText("Shared v2").closest("[data-slot=status-pill]")!.getAttribute("data-tone")).toBe("success")
  expect(screen.queryByText("Draft")).toBeNull()
})

it("a card on screen follows the snapshot from private to shared and back, and asks nothing of its own", () => {
  const card = () => <ArtifactViewerProvider workspaceId="ws-1"><ArtifactChatCard slug="onboarding" /></ArtifactViewerProvider>
  h.result = query({ data: snapshot({ shared_version: 2, private_audience: true }) })
  const view = render(card())
  expect(screen.getByText("Was shared v2").closest("[data-slot=status-pill]")!.getAttribute("data-tone")).toBe("muted")
  expect(screen.queryByText("Shared v2")).toBeNull()
  h.result = query({ data: snapshot({ shared_version: 2, private_audience: false }) })
  view.rerender(card())
  expect(screen.getByText("Shared v2")).toBeInTheDocument()
  expect(screen.queryByText("Was shared v2")).toBeNull()
  h.result = query({ data: snapshot({ shared_version: 2, private_audience: true }) })
  view.rerender(card())
  expect(screen.getByText("Was shared v2")).toBeInTheDocument()
})

it("draws the kind in its registry colour, with the same drawing as the library", () => {
  h.result = query({ data: snapshot() })
  const { container } = renderCard(<ArtifactChatCard slug="onboarding" />)
  const tile = container.querySelector("[data-kind]")!
  expect(tile.getAttribute("data-kind")).toBe("project")
  const art = tile.querySelector<HTMLElement>("[data-kind-art=app]")!
  expect(art.style.getPropertyValue("--kind")).toBe(KIND_ACCENT.project.tint)
})

it("states use the kit status pill: Draft muted, Shared vN success", () => {
  h.result = query({ data: snapshot({ latest_version: 3, shared_version: 2 }) })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  const tone = (text: string) => screen.getByText(text).closest("[data-slot=status-pill]")?.getAttribute("data-tone")
  expect(tone("Draft")).toBe("muted")
  expect(tone("Shared v2")).toBe("success")
})

it("shows Agent working while the server reports a comment the agent is answering", () => {
  h.result = query({ data: snapshot({ comments: [{ id: "c1", version: 2, path: "index.html", selector: "", quote: "", text: "x", status: "working" }] }) })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.getByText("Agent working…").closest("[data-slot=status-pill]")!.getAttribute("data-tone")).toBe("purple")
})

it("shows no Agent working without that server state", () => {
  h.result = query({ data: snapshot({ comments: [{ id: "c1", version: 2, path: "index.html", selector: "", quote: "", text: "x", status: "answered" }] }) })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.queryByText(/Agent working/)).toBeNull()
})

it("shows Draft plus the shared version when a newer draft exists", () => {
  h.result = query({ data: snapshot({ latest_version: 3, shared_version: 2 }) })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.getByText("Draft")).toBeTruthy()
  expect(screen.getByText("Shared v2")).toBeTruthy()
})

it("Open and Comment open the viewer on the right tab and highlight the card", () => {
  h.result = query({ data: snapshot() })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  fireEvent.click(screen.getByRole("button", { name: "Comment on Onboarding flow" }))
  expect(JSON.parse(screen.getByTestId("target").textContent!)).toEqual({ slug: "onboarding", tab: "comments" })
  fireEvent.click(screen.getByRole("button", { name: "Open Onboarding flow" }))
  expect(JSON.parse(screen.getByTestId("target").textContent!)).toEqual({ slug: "onboarding" })
  expect(screen.getByRole("article").getAttribute("data-open")).toBe("true")
  expect(screen.getByRole("article").className).toContain("ring-2 ring-primary")
})

it("rings only the card that opened the viewer when several show the same project", () => {
  h.result = query({ data: snapshot() })
  renderCard(<><ArtifactChatCard slug="onboarding" source="toolu_a" /><ArtifactChatCard slug="onboarding" source="toolu_b" /></>)
  const [first, second] = screen.getAllByRole("article")
  fireEvent.click(within(second).getByRole("button", { name: "Open Onboarding flow" }))
  expect(JSON.parse(screen.getByTestId("target").textContent!)).toEqual({ slug: "onboarding", source: "toolu_b" })
  expect(first.getAttribute("data-open")).toBeNull()
  expect(first.className).not.toContain("ring-2")
  expect(second.getAttribute("data-open")).toBe("true")
  fireEvent.click(within(first).getByRole("button", { name: "Comment on Onboarding flow" }))
  expect(first.getAttribute("data-open")).toBe("true")
  expect(second.getAttribute("data-open")).toBeNull()
})

it.each([403, 404])("a %s shows a restricted card without the name", (status) => {
  h.result = query({ error: new ArtifactRequestError(status, status === 403 ? "forbidden" : "not_found", "x") })
  renderCard(<ArtifactChatCard slug="secret-plan" fallbackName="Secret plan" />)
  expect(screen.getByText("Restricted item · you don’t have access")).toBeTruthy()
  expect(screen.queryByText(/secret/i)).toBeNull()
  expect(screen.queryByRole("button")).toBeNull()
})

it("another error keeps the fallback name and offers Retry", () => {
  const refetch = vi.fn(() => Promise.resolve())
  h.result = query({ error: new ArtifactRequestError(0, "unavailable", "x"), refetch })
  renderCard(<ArtifactChatCard slug="onboarding" fallbackName="Onboarding flow" />)
  expect(screen.getByText("Onboarding flow")).toBeTruthy()
  expect(screen.getByText("Couldn’t load")).toBeTruthy()
  // Nothing loaded, so nothing claims a kind.
  expect(document.querySelector("[data-kind]")!.getAttribute("data-kind")).toBe("unknown")
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(refetch).toHaveBeenCalled()
})

it("shows a skeleton while loading", () => {
  h.result = query({ isPending: true })
  renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.getByLabelText("Loading project").getAttribute("aria-busy")).toBe("true")
})

it("refetches when the step reports a newer version than the cached snapshot", () => {
  const refetch = vi.fn(() => Promise.resolve())
  h.result = query({ data: snapshot({ latest_version: 1 }), refetch })
  renderCard(<ArtifactChatCard slug="onboarding" activity={{ tool: "publish", state: "done", slug: "onboarding", version: 2 }} />)
  expect(refetch).toHaveBeenCalledTimes(1)
})


it.each([
  ["valid", "App"],
  ["ordinary", "App"],
  ["invalid", "App"],
] as const)("labels the actual authorized manifest with %s files", (kind, label) => {
  const data = snapshot({ name: "Dashboard from tool text" })
  if (kind !== "ordinary") data.manifest.files.push({ path: "dashboard.json", media_type: "application/json", content: kind === "valid" ? '{"schema_version":1,"collections":["sales"]}' : '{}' })
  h.result = query({ data })
  const { container } = renderCard(<ArtifactChatCard slug="onboarding" fallbackName="Dashboard" />)
  expect(screen.getByTestId("artifact-card-kind").textContent).toBe(`${label}Draft`)
  expect(container.querySelector("[data-kind]")!.getAttribute("data-kind")).toBe(kind === "valid" ? "dashboard" : "project")
})

it.each([["slides", "Slides"], [undefined, "Artifact"]] as const)("labels Slides only from selected typed metadata (%s)", (kind, label) => {
  const data = Object.assign(snapshot({ name: "Slides from tool text" }), { artifact_kind: kind })
  data.manifest.files.push({ path: "deck.json", media_type: "application/json", content: '{"schema_version":1,"order":["intro"]}' })
  h.result = query({ data })
  const { container } = renderCard(<ArtifactChatCard slug="onboarding" fallbackName="Slides" />)
  expect(screen.getByTestId("artifact-card-kind").textContent).toBe(`${label}Draft`)
  expect(container.querySelector("[data-kind]")!.getAttribute("data-kind")).toBe(label === "Artifact" ? "unknown" : label.toLowerCase())
})

it("labels ambiguous deck and Dashboard markers as an Artifact rather than a positive type", () => {
  const data = Object.assign(snapshot(), { artifact_kind: "slides" })
  data.manifest.files.push({ path: "deck.json", media_type: "application/json", content: '{}' }, { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["sales"]}' })
  h.result = query({ data })
  const { container } = renderCard(<ArtifactChatCard slug="onboarding" />)
  expect(screen.getByTestId("artifact-card-kind").textContent).toBe("ArtifactDraft")
  // Plain copy, never a positive type or a technical reason.
  expect(screen.getByText("Can’t show this version here")).toBeTruthy()
  expect(container.querySelector("[data-kind]")!.getAttribute("data-kind")).toBe("unknown")
})

it("opens the viewer from an agent create card and explains a missing runtime domain", () => {
  const data = snapshot({ interactive: { runtime_url: "", development_same_origin: false, collections: ["orders"] } })
  data.manifest.files.push(
    { path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' },
    { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["orders"]}' },
  )
  h.result = query({ data })
  renderCard(<>
    <ArtifactChatCard slug="onboarding" source="call-1" activity={{ tool: "create", state: "done", slug: "onboarding", version: 2 }} />
    <ArtifactViewerPanel />
  </>)
  fireEvent.click(screen.getByRole("button", { name: "Open Onboarding flow" }))
  expect(screen.getByRole("article")).toHaveAttribute("data-open", "true")
  expect(screen.getByText(/This is a static view/)).toHaveTextContent("CREWSHIP_PAGE_RUNTIME_ORIGIN")
})

it("reports an App the agent made in the running turn, and none from history, a failed step or without access", () => {
  const noteProject = vi.fn()
  const panel = { open() {}, noteChanged() {}, activePageId: null, noteProject }
  const show = (live: boolean, state: "done" | "failed") => {
    renderCard(<SheetPanelProvider value={panel} workspaceId="ws-1"><ArtifactChatCard slug="onboarding" source="call-1" live={live} activity={{ tool: "create", state }} /></SheetPanelProvider>)
    cleanup()
  }
  h.result = query({ data: snapshot() })
  show(false, "done")
  show(true, "failed")
  h.result = query({ error: new ArtifactRequestError(404, "not_found", "gone") })
  show(true, "done")
  expect(noteProject).not.toHaveBeenCalled()
  h.result = query({ data: snapshot() })
  show(true, "done")
  expect(noteProject.mock.calls).toEqual([["onboarding", "call-1"]])
})
