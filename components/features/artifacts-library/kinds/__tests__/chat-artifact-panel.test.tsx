import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { ArtifactProjectSnapshot } from "@/components/features/chat/artifact-context/projects/types"
import { ArtifactViewerProvider, type ArtifactViewerTarget } from "@/components/features/chat/artifact-context/projects/artifact-viewer-context"

const state = vi.hoisted(() => ({ snapshot: undefined as unknown, page: vi.fn(), dialog: vi.fn(), comment: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }), usePathname: () => "/chat" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => { throw new Error("the chat has its own path to the agent") } }))
vi.mock("@/lib/local-draft-seal", () => ({
  createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
  forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))
vi.mock("@/hooks/use-pages", async original => ({ ...await original<object>(), usePage: (...args: unknown[]) => state.page(...args) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-project-data", () => ({
  useArtifactProjectsAvailable: () => true,
  useArtifactProjectSnapshot: () => ({ data: state.snapshot, isLoading: false, error: null, refetch: vi.fn() }),
  useArtifactProjectMutations: () => ({ restore: { mutate: vi.fn() }, share: { mutate: vi.fn() }, comment: { mutate: state.comment } }),
}))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-dashboard-preview", () => ({ ArtifactDashboardPreview: () => <div>Bound dashboard</div> }))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-slides-preview", () => ({ ArtifactSlidesPreview: () => <div>Slides</div> }))
vi.mock("../app/app-data", () => ({ useAppData: () => ({ status: null, pending: false, sources: <div>Data sources</div> }) }))
vi.mock("../../sharing/share-dialog", () => ({ ShareDialog: (props: { item: { name: string; sharedVersion: number | null } }) => { state.dialog(props.item); return <div role="dialog">Share {props.item.name}</div> } }))

import { ChatArtifactPanel } from "../chat-artifact-panel"

const file = (path: string, content = `<body><h1 id="hero">Hi</h1></body>`, media_type = "text/html") => ({ path, content, media_type })
const snapshot = (patch: Partial<ArtifactProjectSnapshot> = {}): ArtifactProjectSnapshot => ({
  page_id: "p1", name: "Launch site", slug: "launch", can_write: true, can_share: true, can_restore: true, can_send_to_agent: true, latest_version: 2, shared_version: 1,
  manifest: { version: 2, entrypoint: "index.html", files: [file("index.html")] }, versions: [{ version: 2 }, { version: 1 }], comments: [], ...patch,
})
const close = vi.fn()
const panel = (target: ArtifactViewerTarget = { slug: "launch" }, covers = false) => <ArtifactViewerProvider workspaceId="ws1" target={target} onTargetChange={close}>
  <ChatArtifactPanel covers={covers} />
</ArtifactViewerProvider>
const frameKind = () => document.querySelector("[data-artifact-frame]")?.getAttribute("data-artifact-frame")

beforeEach(() => { state.snapshot = snapshot(); state.page.mockReset().mockReturnValue({ page: null, error: null }); state.dialog.mockReset(); close.mockReset() })
afterEach(cleanup)

/** Opens the header's one menu and returns the entry with this name. */
async function menuItem(name: string | RegExp) {
  const menu = screen.getByRole("button", { name: /, artifact menu$/ })
  await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
  return screen.findByRole("menuitem", { name })
}

it("opens an App in the Artifacts frame, with its own page one press away and no Agent tab", async () => {
  render(panel())
  expect(frameKind()).toBe("app")
  // The panel is narrow: its row keeps the name, and the version is in the menu.
  expect(screen.queryByRole("button", { name: /^Version/ })).toBeNull()
  expect(await menuItem("Version: v2 · Latest")).toBeInTheDocument()
  fireEvent.keyDown(document.activeElement!, { key: "Escape" })
  expect(screen.getByRole("link", { name: "Open in Artifacts" })).toHaveAttribute("href", "/artifacts/p1?workspace_id=ws1")
  expect(screen.queryByRole("button", { name: "Agent" })).toBeNull()
  expect(screen.queryByRole("button", { name: "All artifacts" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Close viewer" }))
  expect(close).toHaveBeenCalledWith(null)
})

it("goes back to the chat where it covers it", () => {
  render(panel(undefined, true))
  expect(screen.queryByRole("button", { name: "Close viewer" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Back to chat" }))
  expect(close).toHaveBeenCalledWith(null)
})

it("opens the section a card asks for, and again after the person closed it", async () => {
  const view = render(panel({ slug: "launch", tab: "comments" }))
  const drawer = () => document.querySelector("[data-drawer]")!.getAttribute("data-drawer")
  await waitFor(() => expect(drawer()).toBe("comments"))
  await waitFor(() => expect(screen.getByRole("region", { name: "Comment queue" })).toHaveFocus())
  fireEvent.click(screen.getByRole("button", { name: "Close panel" }))
  expect(drawer()).toBe("")
  view.rerender(panel({ slug: "launch", tab: "comments" }))
  await waitFor(() => expect(drawer()).toBe("comments"))
  view.rerender(panel({ slug: "launch", tab: "versions" }))
  await waitFor(() => expect(drawer()).toBe("history"))
  expect(within(screen.getByRole("region", { name: "Version history" })).getAllByRole("listitem")).toHaveLength(2)
})

it("names every one an App, and one that declares data says where it comes from", () => {
  const manifest = file("dashboard.json", JSON.stringify({ schema_version: 1, collections: ["sales"] }), "application/json")
  state.snapshot = snapshot({ manifest: { version: 2, entrypoint: "index.html", files: [file("index.html"), manifest] } })
  render(panel())
  expect(frameKind()).toBe("app")
  expect(screen.getByText("Data sources")).toBeInTheDocument()
  cleanup()
  state.snapshot = snapshot({ manifest: { version: 2, entrypoint: "index.html", files: [file("index.html"), manifest, file("interactive.json", '{"schema_version":1}', "application/json")] } })
  render(panel())
  expect(frameKind()).toBe("app")
  expect(screen.getByText("Data sources")).toBeInTheDocument()
  cleanup()
  state.snapshot = snapshot({ manifest: { version: 2, entrypoint: "index.html", files: [file("index.html")] } })
  render(panel())
  expect(frameKind()).toBe("app")
  expect(screen.queryByText("Data sources")).toBeNull()
})

it("keeps the viewer's own layout for Slides", () => {
  state.snapshot = snapshot({ artifact_kind: "slides", manifest: { version: 2, entrypoint: "deck.html", files: [file("deck.html"), file("slides.json", "{}", "application/json")] } })
  render(panel())
  expect(frameKind()).toBeUndefined()
  expect(screen.getByRole("button", { name: "Close viewer" })).toBeInTheDocument()
})

it("closes the share dialog when the chat opens another artifact", async () => {
  state.page.mockReturnValue({ error: null, page: { slug: "launch", name: "Launch site", immutablePageId: "p1", artifactKind: "project", tally: { total: 0, failed: 0, stale: 0 }, updatedAt: null } })
  const view = render(panel())
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  await screen.findByRole("dialog")
  state.snapshot = snapshot({ page_id: "p2", slug: "other", name: "Other site" })
  view.rerender(panel({ slug: "other" }))
  expect(await screen.findByRole("button", { name: "Other site, artifact menu" })).toBeInTheDocument()
  expect(screen.queryByRole("dialog")).toBeNull()
})

it("reads who has access only when someone shares, and offers it to nobody who may not", async () => {
  render(panel())
  expect(state.page).not.toHaveBeenCalled()
  state.page.mockReturnValue({ error: null, page: { slug: "launch", name: "Launch site", immutablePageId: "p1", artifactKind: "project", tally: { total: 0, failed: 0, stale: 0 }, updatedAt: null } })
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect(await screen.findByRole("dialog")).toHaveTextContent("Share Launch site")
  expect(state.page).toHaveBeenCalledWith("ws1", "@p1")
  expect(state.dialog).toHaveBeenCalledWith(expect.objectContaining({ projectBacked: true, sharedVersion: 1 }))
  cleanup()
  state.snapshot = snapshot({ can_write: false, can_share: false })
  render(panel())
  expect(await menuItem("Copy link")).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Share", hidden: true })).toBeNull()
})

it("offers sharing only to the owner, and lets a failed share be dismissed and tried again", async () => {
  const share = () => screen.queryByRole("button", { name: "Share" })
  state.page.mockReturnValue({ page: null, error: "offline" })
  const view = render(panel())
  for (let i = 0; i < 2; i++) {
    fireEvent.click(share()!)
    fireEvent.click(await screen.findByRole("button", { name: "Dismiss" }))
    expect(screen.queryByRole("alert")).toBeNull()
  }
  fireEvent.click(share()!)
  // The person keeps Edit and stops being the owner while sharing is open.
  state.snapshot = snapshot({ can_share: false })
  view.rerender(panel({ slug: "launch" }))
  expect(screen.queryByRole("alert")).toBeNull()
  expect(share()).toBeNull()
})

it("opens History from the storage notice where the viewer keeps its own layout", async () => {
  state.snapshot = snapshot({ artifact_kind: "slides", manifest: { version: 2, entrypoint: "index.html", files: [file("index.html"), file("deck.json", "{}", "application/json")] }, quota: { used_bytes: 95, limit_bytes: 100, warning: true } })
  render(panel())
  expect(screen.queryByRole("region", { name: "Version history" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: /^(Manage|Review) versions$/ }))
  expect(await screen.findByRole("region", { name: "Version history" })).toBeInTheDocument()
})
