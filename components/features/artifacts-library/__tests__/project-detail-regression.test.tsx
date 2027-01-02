// UI lifecycle tests use a cipher seam (as in artifact-viewer-panel.test.tsx);
// real-browser tests cover draft encryption and server admission.
vi.mock("@/hooks/use-workspace", async original => ({ ...await original<object>(), useWorkspace: () => ({ workspaceId: "ws1", role: state.role, capabilities: null, loading: false }) }))
vi.mock("@/lib/local-draft-seal", () => ({
 createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
 forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"
import type { ArtifactComment, ArtifactProjectSnapshot } from "@/components/features/chat/artifact-context/projects/types"
import type { PageView } from "@/hooks/use-pages"

const state = vi.hoisted(() => ({
  projects: true,
  role: "ADMIN",
  pages: [] as PageView[],
  snapshot: undefined as ArtifactProjectSnapshot | undefined,
  error: null as Error | null,
  dispatch: vi.fn(),
  dispatchHook: vi.fn(),
  comment: vi.fn(),
  refetch: vi.fn(),
  version: undefined as number | undefined,
}))

// The library's own data around the detail; the detail itself stays real.
// Per-user preferences as plain state; the hook's server sync is its own test.
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, initial: T) => { const [value, set] = useState<T>(initial); return [value, set, { ready: true }] as const } }
})
vi.mock("@/hooks/use-page-folders", () => ({ usePageFolders: () => ({ folders: [], loading: false, error: null, supported: true, refresh: () => {}, reread: async () => {} }) }))
vi.mock("@/components/features/chat/artifact-context/new-artifact/use-artifact-capabilities", () => ({
  useArtifactCapabilities: () => ({ projects: true, dashboards: false, slides: false, documents: false, sheets: false, pages: false }),
}))
vi.mock("@/components/layout/secondary-panel", async importOriginal => ({ ...(await importOriginal<typeof import("@/components/layout/secondary-panel")>()), SecondaryPanel: ({ label, children }: { label: string; children: React.ReactNode }) => <aside aria-label={label}>{children}</aside> }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "owner" } } }) }))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-slides-preview", () => ({ ArtifactSlidesPreview: ({ selectMode }: { selectMode: boolean }) => <div data-testid="library-slides" data-select-mode={String(selectMode)}>Library typed Slides</div> }))
// The Artifacts detail draws typed Slides in its own frame view (kinds/slides); the deck read is the existing hook.
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-slides", () => ({ useArtifactSlides: () => ({ scope: "s", enabled: true, projection: undefined, error: false, downloadPDF: async () => null }) }))
vi.mock("@/components/features/artifacts-library/kinds/design/library-publication", () => ({ LibraryPublishControl: () => null, LibraryPinNotice: () => null, usePinnedLibrary: () => null }))
vi.mock("@/hooks/use-pages", async importOriginal => ({
  ...(await importOriginal<typeof import("@/hooks/use-pages")>()),
  usePages: () => ({ pages: state.pages, loading: false, error: null, refresh: vi.fn() }),
}))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({
  useArtifactAgentDispatch: (...args: unknown[]) => {
    state.dispatchHook(...args)
    return { dispatch: state.dispatch, ready: true }
  },
}))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-project-data", () => ({
  useArtifactProjectsAvailable: () => state.projects,
  useArtifactProjectSnapshot: (_workspace: string, _slug: string | null, version?: number) => {
    state.version = version
    return { data: state.snapshot, error: state.error, isError: Boolean(state.error), isLoading: false, refetch: state.refetch }
  },
  useArtifactProjectMutations: () => ({
    restore: { mutate: vi.fn(), isPending: false },
    share: { mutate: vi.fn(), isPending: false },
    comment: { mutate: state.comment, isPending: false },
  }),
}))

import { toPageView } from "@/hooks/use-pages"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { ArtifactsLibrary } from "../artifacts-library"
import { fetchLater } from "../later"

// Here already, as after a moment on the library; later.test.tsx covers the wait.
beforeAll(async () => { await fetchLater() })
const withQuery = (ui: React.ReactElement) => <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>

const saved: ArtifactComment = {
  id: "comment-1", task_id: "task-1", version: 3, path: "index.html",
  selector: "#heading", quote: "Hello", text: "Use the new heading",
}

beforeEach(() => {
  state.pages = [toPageView({ id: "page-1", slug: "launch", name: "Launch", owner: "user/owner", artifact_kind: "project" })]
  state.snapshot = {
    page_id: "page-1", name: "Launch", slug: "launch", can_write: true, can_share: true, can_restore: true, can_send_to_agent: true,
    origin: { chat_id: "source-chat", agent_id: "source-agent" },
    latest_version: 3, shared_version: 2,
    manifest: { version: 3, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: '<body><h1 id="heading">Hello</h1></body>' }] },
    versions: [{ version: 3, message: "Latest changes" }, { version: 2, message: "Shared changes" }],
    comments: [],
  }
  state.error = null
  state.version = undefined
  state.dispatch.mockReset().mockResolvedValue(true)
  state.dispatchHook.mockReset()
  state.refetch.mockReset().mockImplementation(async () => ({ data: state.snapshot, error: state.error }))
  state.comment.mockReset().mockImplementation((_body: unknown, callbacks: { onSuccess: (comment: ArtifactComment) => void }) => callbacks.onSuccess(saved))
})
afterEach(() => { cleanup(); state.projects = true; state.role = "ADMIN"; vi.unstubAllGlobals() })
vi.mock("@/hooks/use-artifact-project", () => ({ useArtifactProject: () => ({
  query: { data: state.snapshot }, restore: {}, share: {}, comment: {}, save: {},
}) }))

const open = () => render(withQuery(<ArtifactsLibrary workspaceId="workspace-1" item="page-1" onSelect={vi.fn()} />))

// The composer opens once the private local draft has loaded. Comment sits in the frame's tools slot (#5132).
async function compose() {
  fireEvent.click(await screen.findByRole("button", { name: "Add a comment" }))
  const frame = screen.getByTitle(/Preview of/) as HTMLIFrameElement
  act(() => window.dispatchEvent(new MessageEvent("message", {
    source: frame.contentWindow,
    data: { type: "crewship-artifact-select", selector: "#heading", quote: "Hello" },
  })))
  const box = screen.getByRole("textbox", { name: "Comment" })
  await waitFor(() => expect(box).not.toBeDisabled())
  fireEvent.change(box, { target: { value: saved.text } })
}

/** Opens the header's one menu and returns the entry with this name. */
async function menuItem(name: string | RegExp) {
  const menu = screen.getByRole("button", { name: /, artifact menu$/ })
  await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
  return screen.findByRole("menuitem", { name })
}

it("opens History and Comments in the frame drawer without losing an unsent anchored comment", async () => {
  open()
  await compose()
  fireEvent.click(await menuItem("Version history"))
  expect(screen.getByRole("region", { name: "Version history" })).toBeVisible()
  fireEvent.click(await menuItem("Comments"))
  expect(screen.getByRole("region", { name: "Comment queue" })).toBeVisible()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue(saved.text)
  expect(state.version).toBeUndefined()
  expect(state.comment).not.toHaveBeenCalled()
})

it("lays a static project out as an App: version in view, Propose in the Agent drawer", async () => {
  open()
  expect(await screen.findByRole("button", { name: "Version: v3 · Latest" })).toBeInTheDocument()
  expect(screen.queryByRole("tab", { name: "Preview" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Agent" }))
  expect(screen.getByRole("radio", { name: "Propose" })).not.toBeDisabled()
})

it("starts the source agent only after saving the exact library comment", async () => {
  open()
  await compose()
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  expect(state.comment).toHaveBeenCalledWith({
    version: 3, path: "index.html", selector: "#heading", quote: "Hello", text: saved.text, send_to_agent: true,
  }, expect.anything())
  await waitFor(() => expect(state.dispatch).toHaveBeenCalledWith(saved))
  expect(state.dispatchHook).toHaveBeenCalledWith("workspace-1", "page-1", state.snapshot!.origin, true)
  expect(await screen.findByText("Comment sent to the agent")).toBeInTheDocument()
})

it("retries delivery of the saved task without creating a second comment", async () => {
  state.dispatch.mockResolvedValueOnce(false).mockResolvedValueOnce(true)
  open()
  await compose()
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  expect(await screen.findByText("The agent did not start")).toBeInTheDocument()
  const current = { ...saved, author: "owner", status: "pending" as const, delivery_retryable: true }
  state.snapshot!.comments = [current]
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(await screen.findByText("Comment sent to the agent")).toBeInTheDocument()
  expect(state.refetch).toHaveBeenCalledTimes(1)
  expect(state.dispatch).toHaveBeenNthCalledWith(1, saved)
  expect(state.dispatch).toHaveBeenNthCalledWith(2, current)
  expect(state.comment).toHaveBeenCalledTimes(1)
})

it.each([false, undefined])("refuses a library Retry when fresh delivery eligibility is %s", async deliveryRetryable => {
  state.dispatch.mockResolvedValue(false)
  open()
  await compose()
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  expect(await screen.findByText("The agent did not start")).toBeInTheDocument()
  state.snapshot!.comments = [{ ...saved, author: "owner", status: "pending", delivery_retryable: deliveryRetryable }]
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Retry" })) })
  expect(state.refetch).toHaveBeenCalledTimes(1)
  expect(state.dispatch).toHaveBeenCalledTimes(1)
  expect(state.comment).toHaveBeenCalledTimes(1)
  expect(screen.queryByText("Comment sent to the agent")).toBeNull()
})

it("never reports agent delivery when the server provides no source chat", async () => {
  state.snapshot!.origin = null
  open()
  await compose()
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  expect(await screen.findByText("Comment saved for the agent")).toBeInTheDocument()
  expect(state.dispatch).not.toHaveBeenCalled()
  expect(screen.queryByText("Comment sent to the agent")).toBeNull()
})

it("routes explicit server-typed Slides while keeping a reader inert", () => {
  state.pages = [toPageView({ id: "page-1", slug: "launch", name: "Launch", owner: "user/owner", artifact_kind: "slides", artifact_shared_version: 2 })]
  state.snapshot!.artifact_kind = "slides"
  state.snapshot!.can_write = false
  state.snapshot!.versions = []
  state.snapshot!.manifest.version = 2
  state.snapshot!.manifest.files.push({ path: "deck.json", media_type: "application/json", content: '{"schema_version":1,"order":["intro"]}' })
  open()
  expect(document.querySelector('[data-artifact-frame="slides"]')).not.toBeNull()
  expect(screen.getByLabelText("Loading slides")).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: /Select on the slide/ })).toBeNull()
  expect(screen.queryByRole("textbox", { name: "Comment on the slide" })).toBeNull()
  expect(screen.getByRole("button", { name: /^Status:/ })).toHaveAttribute("data-status", "readonly")
})

it("opens the version an address pins (a shared-version link), not Latest (#4995)", () => {
  render(withQuery(<ArtifactsLibrary workspaceId="workspace-1" item="page-1" version={2} onSelect={vi.fn()} />))
  expect(state.version).toBe(2)
})

// A design system is a project the catalog calls an App until it is read; the frame must
// still open it as a Design library, not the App view's fallback (the legacy viewer chrome).
it("opens a design-system project as a Design library with the frame's title, history, comments and edit source", async () => {
  vi.stubEnv("NEXT_PUBLIC_ARTIFACT_DESIGN_SYSTEM", "true")
  try {
    const tokens = JSON.stringify({ schema_version: 1, name: "Harbor", colors: { ink: "#0e1726" }, typography: {}, spacing: {}, radii: {}, components: [] })
    state.snapshot!.manifest.files.push({ path: "design-system.json", media_type: "application/json", content: tokens })
    state.snapshot!.comments = [{ ...saved, author: "owner", status: "pending" }]
    open()
    await waitFor(() => expect(document.querySelector('[data-artifact-frame="design"]')).not.toBeNull())
    expect(document.querySelector("[data-kind-mode]")).toHaveAttribute("data-kind-mode", "library")
    expect(screen.getByRole("region", { name: "Colors" })).toBeInTheDocument()
    // No second viewer chrome inside the frame.
    expect(screen.queryByText("Comments for agent")).toBeNull()
    expect(screen.queryByRole("tab", { name: "Preview" })).toBeNull()
    expect(screen.queryByRole("tablist", { name: "Artifact detail" })).toBeNull()
    expect(screen.queryByRole("region", { name: "Comments beside preview" })).toBeNull()
    // What the viewer offered stays reachable through the frame.
    expect(screen.getByRole("link", { name: "Edit source" })).toHaveAttribute("href", expect.stringContaining("edit=1"))
    expect(screen.getByRole("button", { name: "Version: v3 · Latest" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "History" }))
    expect(screen.getByRole("region", { name: "Version history" })).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Comments" }))
    expect(screen.getByRole("region", { name: "Comment queue" })).toHaveTextContent(saved.text)
  } finally { vi.unstubAllEnvs() }
})

it("explains an interactive App without server admission instead of labeling it static", async () => {
  state.snapshot!.manifest.files.push(
    { path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' },
    { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["orders"]}' },
  )
  open()
  // Said on the page itself, and again with the status.
  expect(await screen.findByText(/This is a static view: the \w+.s own code can.t run here/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: "Status: Static view" }))
  expect(await screen.findByRole("dialog", { name: "Status" })).toHaveTextContent(/This is a static view.*server did not enable interactive preview/i)
  expect(screen.queryByText("Runs isolated")).toBeNull()
})

it.each([390, 1440])("shows the missing domain directly in the hosted library at %i px with projects off", async width => {
  vi.stubGlobal("innerWidth", width)
  state.projects = false
  state.snapshot!.interactive = { runtime_url: "", development_same_origin: false, collections: ["orders"] }
  state.snapshot!.manifest.files = [
    { path: "index.html", media_type: "text/html", content: '<p>Loading…</p><script>crewship.data.get("orders")</script>' },
    { path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' },
    { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["orders"]}' },
  ]
  open()
  expect(await screen.findByText(/This is a static view/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: "Status: Static view" }))
  expect(await screen.findByRole("dialog", { name: "Status" })).toHaveTextContent("CREWSHIP_PAGE_RUNTIME_ORIGIN")
  expect(screen.queryByTitle("Artifact preview")).toBeNull()
  expect(screen.queryByText("Edit source")).toBeNull()
})

// People with Edit have no Share, where the list used to be alone.
it.each([
  ["a person with Edit", { can_write: true, can_share: false }, true],
  ["a reader", { can_write: false, can_share: false }, false],
])("offers what clients sent to %s: %o", async (_who, rights, offered) => {
  state.role = "MEMBER"
  state.pages = [toPageView({ id: "page-1", slug: "launch", name: "Launch", owner: "user/someone-else", artifact_kind: "project" })]
  const content = JSON.stringify({ schema_version: 1, title: "Garden", screens: [{ id: "a", title: "A", blocks: [{ id: "h", type: "heading", text: "Hello", level: 1 }] }] })
  state.snapshot = { ...state.snapshot!, ...rights, can_restore: false, can_send_to_agent: false, manifest: { version: 3, entrypoint: "app.json", files: [{ path: "app.json", media_type: "application/json", content }] } }
  const asked: string[] = []
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    if (String(url).includes("client-links")) asked.push(String(url))
    return new Response(JSON.stringify(String(url).includes("client-links") ? { email_configured: false, links_enabled: true, standing: "edit", clients: [{ id: "c1", name: "Jana", state: "active", expires_at: "2027-01-21T00:00:00Z", answers_closed: false, has_code: false, devices: 1 }] } : {}))
  }))
  open()
  await screen.findByRole("heading", { name: "Hello" })
  expect(screen.queryByRole("button", { name: "Share" })).toBeNull()
  if (!offered) {
    await menuItem("Copy link")
    expect(screen.queryByRole("menuitem", { name: "Client answers" })).toBeNull()
    return expect(asked).toEqual([])
  }
  await waitFor(() => expect(asked).toHaveLength(1))
  fireEvent.click(await menuItem("Client answers"))
  expect(await screen.findByRole("button", { name: "Answers and messages: Jana" })).toBeVisible()
  expect(screen.queryByRole("button", { name: /Revoke|New link|Close answers|Delete client/ })).toBeNull()
})
