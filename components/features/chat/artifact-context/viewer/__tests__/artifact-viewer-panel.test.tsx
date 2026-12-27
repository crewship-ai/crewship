// UI lifecycle tests use a cipher seam; real browser tests cover encryption/admission.
vi.mock("@/lib/local-draft-seal", () => ({
 createLocalDraftCipher: async () => ({ seal: async (text:string) => text, open: async (text:string) => text, close() {} }),
 forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))
import { act, cleanup, fireEvent, render as renderPlain, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactElement } from "react"
import { purgeOtherArtifactDrafts, setArtifactDraftStore, suspendOtherArtifactDrafts } from "@/lib/artifact-drafts"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { ArtifactComment, ArtifactProjectSnapshot } from "../../projects/types"
import type { ArtifactViewerTarget } from "../../projects/artifact-viewer-context"

const state = vi.hoisted(() => ({
  agentHook:vi.fn(),
  userId: "user-me",
  target: null as ArtifactViewerTarget | null,
  close: vi.fn(),
  snapshot: { data: undefined as unknown, isLoading: false, error: null as unknown, refetch: vi.fn() },
  versionArg: [] as (number | undefined)[],
  restore: vi.fn(), share: vi.fn(), comment: vi.fn(),
  sendToAgent: undefined as undefined | ((request: unknown) => Promise<boolean>),
}))

vi.mock("@/hooks/use-artifact-agent-dispatch",()=>({useArtifactAgentDispatch:(...args:unknown[])=>{state.agentHook(...args);return {dispatch:vi.fn(),ready:false}}}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: state.userId } } }) }))
vi.mock("../../projects/artifact-viewer-context", () => ({
  useArtifactViewer: () => ({ workspaceId: "ws1", target: state.target, open: vi.fn(), close: state.close, sendToAgent: state.sendToAgent }),
}))
vi.mock("../../projects/use-artifact-project-data", () => ({
  useArtifactProjectSnapshot: (_ws: string, _slug: string | null, version?: number) => { state.versionArg.push(version); return state.snapshot },
  useArtifactProjectMutations: () => ({
    restore: { mutate: state.restore, isPending: false },
    share: { mutate: state.share, isPending: false },
    comment: { mutate: state.comment, isPending: false },
  }),
}))

vi.mock("../artifact-dashboard-preview", () => ({ ArtifactDashboardPreview: () => <div>Bound dashboard</div> }))
vi.mock("../artifact-slides-preview", () => ({ ArtifactSlidesPreview: () => <div>Typed slides preview</div> }))
vi.mock("../artifact-interactive-preview", () => ({ ArtifactInteractivePreview: (props: { canWrite: boolean; codeVersion: number; rememberViewerPrefs?: boolean }) => <div data-viewer-filters={String(Boolean(props.rememberViewerPrefs))}>Interactive runtime canWrite={String(props.canWrite)} v{props.codeVersion}</div> }))

vi.mock("@/components/features/app-kit/app-kit-view", () => ({ default: ({ check }: { check: { app: { title: string } | null } }) => <div>{check.app ? `App ${check.app.title}` : "App refused"}</div> }))

import { ArtifactViewerPanel, commentQueueChip } from "../artifact-viewer-panel"
import * as projectClient from "../../projects/client"

const { parseArtifactProject } = projectClient
const render = (view: ReactElement) => renderPlain(view, { wrapper: ({ children }) => <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider> })
/** The attached files are listed before Share can be pressed. */
async function confirmShare() {
  await waitFor(() => expect(screen.getByRole("button", { name: "Share v3" })).toBeEnabled())
  expect(projectClient.fetchShareContents).toHaveBeenCalledWith("ws1", "launch", 3, expect.anything())
  fireEvent.click(screen.getByRole("button", { name: "Share v3" }))
}

const html = (name: string) => ({ path: name, content: `<body><h1 id="hero">Big  idea</h1>${name}</body>`, media_type: "text/html" })
function snap(patch: Partial<ArtifactProjectSnapshot> = {}): ArtifactProjectSnapshot {
  return {
    page_id: "p1", name: "Launch site", slug: "launch", can_write: true, can_share: true, can_restore: true, can_send_to_agent: true, latest_version: 3, shared_version: 2,
    manifest: { version: 3, entrypoint: "home.html", files: [html("about.html"), { path: "a.css", content: "", media_type: "text/css" }, html("home.html"), html("contact.html")] },
    versions: [
      { version: 1, message: "First", actor: "Ada", created_at: "2026-10-20T10:00:00Z" },
      { version: 2, message: "Hero", actor: "Agent", created_at: "2026-10-21T10:00:00Z" },
      { version: 3, message: "Restore", actor: "Ada", created_at: "2026-10-22T10:00:00Z", restored_from: 1 },
    ],
    comments: [],
    ...patch,
  }
}
const err = (status: number, code: string) => Object.assign(new Error(code), { status, code })

beforeEach(() => {
  // Only desktop Chrome runs an App; elsewhere it shows its static view.
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
  vi.spyOn(projectClient, "fetchShareContents").mockResolvedValue({ source: [], files: [], live: false, notPictures: [] })
  vi.spyOn(projectClient, "previewArtifactShare").mockResolvedValue({ endsPrivate: false, version: 3, latestVersion: 3, subjects: [], withheldCrews: false, withheldCanEdit: false, folder: "", folderAgents: "none", publicLinks: [], clientLinks: [], reviewToken: "" })
  state.userId = "user-me"
  state.target = { slug: "launch" }
  state.snapshot = { data: snap(), isLoading: false, error: null, refetch: vi.fn() }
  state.versionArg = []
  for (const fn of [state.restore, state.share, state.comment, state.close]) fn.mockReset()
  state.sendToAgent = undefined
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

function selectHero() {
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  expect(screen.getByText(/Click a part of the screen/)).toBeInTheDocument()
  const frame = screen.getByTitle(/Preview of/) as HTMLIFrameElement
  act(() => { window.dispatchEvent(new MessageEvent("message", { source: frame.contentWindow, data: { type: "crewship-artifact-select", selector: "#hero", quote: "Big  idea" } })) })
}
const history = () => within(screen.getByRole("region", { name: "Version history" }))

it("renders nothing without a target", async () => {
  state.target = null
  const { container } = render(<ArtifactViewerPanel />)
  expect(container).toBeEmptyDOMElement()
})

it("shows header, version switch and the screens with the entrypoint first", async () => {
  render(<ArtifactViewerPanel />)
  expect(screen.getByRole("heading", { name: "Launch site" })).toBeInTheDocument()
  expect(screen.getByText("Draft")).toBeInTheDocument()
  expect(within(screen.getByRole("radiogroup", { name: "Version" })).getAllByRole("radio").map(el => el.textContent)).toEqual(["Latest · v3", "Shared · v2"])
  const screens = within(screen.getByRole("radiogroup", { name: "Screen" })).getAllByRole("radio").map(el => el.textContent)
  expect(screens).toEqual(["Home", "About", "Contact"])
  fireEvent.click(within(screen.getByRole("radiogroup", { name: "Screen" })).getByRole("radio", { name: "Contact" }))
  expect((screen.getByTitle(/Preview of/) as HTMLIFrameElement).getAttribute("srcdoc")).toContain("contact.html")
  expect(screen.getByText("A comment starts the agent only when you choose Send to agent.")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Close viewer" }))
  expect(state.close).toHaveBeenCalled()
})

it("hides the Shared segment when the latest version is shared", async () => {
  state.snapshot.data = snap({ shared_version: 3 })
  render(<ArtifactViewerPanel />)
  expect(within(screen.getByRole("radiogroup", { name: "Version" })).getAllByRole("radio")).toHaveLength(1)
  expect(screen.getByText("Shared")).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Share" })).toBeNull()
})

it("offers the shared version again while the artifact is private", async () => {
  state.snapshot.data = snap({ shared_version: 3, private_audience: true })
  vi.mocked(projectClient.previewArtifactShare).mockResolvedValue({ endsPrivate: true, version: 3, latestVersion: 3, subjects: [], withheldCrews: false, withheldCanEdit: false, folder: "", folderAgents: "none", publicLinks: [], clientLinks: [], reviewToken: "list-1" })
  render(<ArtifactViewerPanel />)
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect(await screen.findByText(/This artifact stops being private./)).toBeInTheDocument()
  await confirmShare()
  expect(state.share).toHaveBeenCalledWith({ base_version: 3, version: 3, confirm: true, review_token: "list-1" }, expect.anything())
})

it("never says Shared while the artifact is private: the header, the switch, the notice and the history", () => {
  state.snapshot.data = snap({ shared_version: 3, private_audience: true })
  const { unmount } = render(<ArtifactViewerPanel />)
  expect(screen.getAllByText("Was shared").length).toBeGreaterThan(0)
  expect(screen.queryByText("Shared")).toBeNull()
  unmount()
  state.snapshot.data = snap({ private_audience: true, manifest: { ...snap().manifest, version: 2 } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText("Draft")).toBeInTheDocument()
  expect(screen.getByRole("radio", { name: "Was shared · v2" })).toBeInTheDocument()
  expect(screen.getByText(/You see v2, which was shared. The artifact is private now, so readers can’t open it. Latest is v3./)).toBeInTheDocument()
  expect(screen.queryByText(/people with the link/)).toBeNull()
})

it("switches to the shared version and offers to share the latest", async () => {
  render(<ArtifactViewerPanel />)
  fireEvent.click(screen.getByRole("radio", { name: "Shared · v2" }))
  expect(state.versionArg.at(-1)).toBe(2)
  cleanup()
  state.snapshot.data = snap({ manifest: { ...snap().manifest, version: 2 } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(/You see the shared version v2, the one people with the link get. Latest is v3./)).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Select" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Share v3…" }))
  expect(state.share).not.toHaveBeenCalled()
  await confirmShare()
  expect(state.share).toHaveBeenCalledWith({ base_version: 3, version: 3 }, expect.anything())
})

it("offers Back to chat in fullscreen", async () => {
  render(<ArtifactViewerPanel variant="fullscreen" />)
  expect(screen.getByRole("button", { name: "Back to chat" })).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Close viewer" })).toBeNull()
})

it.each([["Send to agent", true], ["Save comment", false]] as const)("%s posts the exact anchor with send_to_agent=%s", async (button, send) => {
  render(<ArtifactViewerPanel />)
  selectHero()
  expect(screen.getByText(/On #hero/)).toHaveTextContent("On #hero · “Big idea” · v3")
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Make it bolder" } })
  fireEvent.click(screen.getByRole("button", { name: button }))
  expect(state.comment).toHaveBeenCalledWith(
    { version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Make it bolder", send_to_agent: send },
    expect.anything(),
  )
  act(() => state.comment.mock.calls[0][1].onSuccess({}))
  expect(screen.queryByRole("textbox", { name: "Comment" })).toBeNull()
})

it("keeps the segmented screen switch for up to four screens and adds a compact select only beyond", async () => {
  render(<ArtifactViewerPanel />)
  expect(screen.getByRole("radiogroup", { name: "Screen" }).parentElement!.className).not.toContain("hidden")
  expect(screen.queryByRole("combobox", { name: "Screen (compact)" })).toBeNull()
  cleanup()
  const five = ["home.html", "a.html", "b.html", "c.html", "d.html"].map(html)
  state.snapshot.data = snap({ manifest: { version: 3, entrypoint: "home.html", files: five } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByRole("combobox", { name: "Screen (compact)" })).toBeInTheDocument()
})

it("labels screens by their <title>", async () => {
  const titled = (path: string, title: string) => ({ path, content: `<title>${title}</title><body>x</body>`, media_type: "text/html" })
  state.snapshot.data = snap({ manifest: { version: 3, entrypoint: "plans.html", files: [titled("plans.html", "Our plans"), titled("faq.html", "Questions")] } })
  render(<ArtifactViewerPanel />)
  expect(within(screen.getByRole("radiogroup", { name: "Screen" })).getAllByRole("radio").map(el => el.textContent)).toEqual(["Our plans", "Questions"])
  expect(screen.getByTitle("Preview of Our plans")).toBeInTheDocument()
})

it("drops the sent notice when a new version arrives or a new selection starts", async () => {
  const send = async () => {
    selectHero()
    await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Bolder" } })
    fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
    act(() => state.comment.mock.calls.at(-1)![1].onSuccess({}))
    expect(screen.getByText("Comment saved for the agent")).toBeInTheDocument()
  }
  const { rerender } = render(<ArtifactViewerPanel />)
  await send()
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  expect(screen.queryByText("Comment saved for the agent")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  await send()
  state.snapshot = { ...state.snapshot, data: snap({ latest_version: 4, manifest: { ...snap().manifest, version: 4 } }) }
  rerender(<ArtifactViewerPanel />)
  expect(screen.queryByText("Comment saved for the agent")).toBeNull()
})

it("keeps the draft and shows one conflict banner on a version conflict", async () => {
  render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Keep me" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  act(() => state.comment.mock.calls[0][1].onError(err(409, "artifact_version_conflict")))
  act(() => state.comment.mock.calls[0][1].onError(err(409, "artifact_version_conflict")))
  expect(screen.getAllByText("Changed meanwhile")).toHaveLength(1)
  expect(screen.getByText(/Someone saved a newer version while you were working\. Nothing was overwritten\. Your comment and selection are kept/)).toBeInTheDocument()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Keep me")
  fireEvent.click(screen.getByRole("button", { name: "Reload and reapply" }))
  expect(state.snapshot.refetch).toHaveBeenCalled()
})

it("asks for a new selection when the anchor no longer matches", async () => {
  render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Draft" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  act(() => state.comment.mock.calls[0][1].onError(err(409, "artifact_anchor_mismatch")))
  expect(screen.getByText("This element changed. Select it again.")).toBeInTheDocument()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Draft")
  expect(screen.getByRole("button", { name: "Send to agent" })).toBeDisabled()
})

it("warns about quota and reports a full history", async () => {
  state.snapshot.data = snap({ quota: { used_bytes: 8 * 1024 * 1024, limit_bytes: 10 * 1024 * 1024, warning: true } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText("This project is close to its limit")).toBeInTheDocument()
  expect(screen.getByText(/8\.0 MB of 10 MB \(80%\)\. History is never deleted without you\./)).toBeInTheDocument()
  expect(screen.getByRole("progressbar", { name: "History storage used" })).toHaveAttribute("aria-valuenow", "80")
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "x" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  act(() => state.comment.mock.calls[0][1].onError(err(413, "artifact_history_quota")))
  expect(screen.getByText("Saving is paused")).toBeInTheDocument()
  expect(screen.getByText(/History is full, so this was not saved\. Your comment stays here/)).toBeInTheDocument()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("x")
})

it("restores against the latest version from the history list", async () => {
  render(<ArtifactViewerPanel />)
  expect(screen.queryByRole("region", { name: "Version history" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "History" }))
  const rows = history().getAllByRole("listitem")
  expect(rows.map(row => row.querySelector("[data-slot=version-number]")?.textContent)).toEqual(["v3", "v2", "v1"])
  expect(within(rows[0]).getByText("Latest")).toBeInTheDocument()
  expect(within(rows[1]).getByText("Shared")).toBeInTheDocument()
  expect(within(rows[0]).getByText(/Restored from v1/)).toBeInTheDocument()
  expect(within(rows[0]).getByText("Ada · Restore")).toBeInTheDocument()
  expect(within(rows[0]).queryByRole("button", { name: /Restore as/ })).toBeNull()
  fireEvent.click(within(rows[2]).getByRole("button", { name: "Restore as new version" }))
  expect(state.restore).toHaveBeenCalledWith({ base_version: 3, version: 1 }, expect.anything())
  act(() => state.restore.mock.calls[0][1].onSuccess({ version: 4 }))
  expect(screen.getByText("Restored v1 as v4 · nothing deleted")).toBeInTheDocument()
  fireEvent.click(within(history().getAllByRole("listitem")[2]).getByRole("button", { name: "View" }))
  expect(state.versionArg.at(-1)).toBe(1)
})

it("opens history for target.tab=versions", async () => {
  state.target = { slug: "launch", tab: "versions" }
  render(<ArtifactViewerPanel />)
  expect(screen.getByRole("region", { name: "Version history" })).toHaveFocus()
})

it("keeps an unsent comment when a card asks for the comments or history of the same project", async () => {
  const { rerender } = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Bolder" } })
  state.target = { slug: "launch", tab: "comments" }
  rerender(<ArtifactViewerPanel />)
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Bolder")
  state.target = { slug: "launch", tab: "versions" }
  rerender(<ArtifactViewerPanel />)
  expect(screen.getByRole("region", { name: "Version history" })).toHaveFocus()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Bolder")
})

it("names the reader's own comments You and never shows a raw account id", async () => {
  state.snapshot.data = snap({ comments: [
    comment({ id: "c1", path: "home.html", text: "Mine", author: "user-me" }),
    comment({ id: "c2", path: "home.html", text: "Theirs", author: "cmuxw94hh0001de39519d" }),
  ] })
  render(<ArtifactViewerPanel />)
  const queue = within(screen.getByLabelText("Comment queue"))
  expect(queue.getByText(/^You · /)).toBeInTheDocument()
  expect(queue.queryByText(/cmuxw94hh0001de39519d|user-me/)).toBeNull()
})

it("Send to agent starts the agent in this chat for the saved comment and offers a retry when it does not start", async () => {
  const sendToAgent = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true)
  state.sendToAgent = sendToAgent
  state.snapshot.data=snap({origin:{chat_id:"origin-chat",agent_id:"origin-agent"}})
  render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Bolder" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  const saved = { id: "cm9", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Bolder", task_id: "t9" }
  await act(async () => { state.comment.mock.calls.at(-1)![1].onSuccess(saved) })
  expect(sendToAgent).toHaveBeenCalledWith({ pageId: "p1", comment: saved })
  expect(await screen.findByText(/agent did not start/i)).toBeInTheDocument()
  state.snapshot.data = snap({origin:{chat_id:"origin-chat",agent_id:"origin-agent"}})
  state.snapshot.refetch.mockResolvedValue({data:snap({origin:{chat_id:"origin-chat",agent_id:"origin-agent"},comments:[{...saved,author:"user-me",status:"pending",delivery_retryable:true}]}),error:null})
  // A real snapshot update preserves the original failed delivery state.
  // The fresh read then authorizes retry of that same saved task.
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Retry" })) })
  expect(sendToAgent).toHaveBeenCalledTimes(2)
  expect(await screen.findByText("Comment sent to the agent")).toBeInTheDocument()
  expect(screen.queryByText(/agent did not start/i)).toBeNull()
})

it("Save only never starts the agent", async () => {
  const sendToAgent = vi.fn().mockResolvedValue(true)
  state.sendToAgent = sendToAgent
  render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Later" } })
  fireEvent.click(screen.getByRole("button", { name: "Save comment" }))
  await act(async () => { state.comment.mock.calls.at(-1)![1].onSuccess({ id: "cm8", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Later" }) })
  expect(sendToAgent).not.toHaveBeenCalled()
})

it("says so when the screen has nothing a comment can anchor to", async () => {
  const bare = { path: "home.html", content: "<body><h1>No ids here</h1></body>", media_type: "text/html" }
  state.snapshot.data = snap({ manifest: { ...snap().manifest, entrypoint: "home.html", files: [bare] } })
  render(<ArtifactViewerPanel />)
  expect(screen.queryByText(/nothing on this screen can take a comment/i)).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  expect(screen.getByText(/nothing on this screen can take a comment/i)).toBeInTheDocument()
})

it("does not warn on a screen with anchorable parts", async () => {
  render(<ArtifactViewerPanel />)
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  expect(screen.queryByText(/nothing on this screen can take a comment/i)).toBeNull()
})

it("names version authors You or Agent instead of account and run ids", async () => {
  state.target = { slug: "launch", tab: "versions" }
  state.snapshot.data = snap({ versions: [
    { version: 1, message: "First", actor: "user-me", created_at: "2026-10-20T10:00:00Z" },
    { version: 2, message: "Bolder plans", actor: "agent:cmuxw95k60027db59c6f2:msg_1793118136200864661_c3b6aa1c9005c313", created_at: "2026-10-21T10:00:00Z" },
    { version: 3, message: "Restore version 1", actor: "cmuxw94hh0001de39519d", created_at: "2026-10-22T10:00:00Z", restored_from: 1 },
  ] })
  render(<ArtifactViewerPanel />)
  const rows = history()
  expect(rows.getByText("You · First")).toBeInTheDocument()
  expect(rows.getByText("Agent · Bolder plans")).toBeInTheDocument()
  expect(rows.getByText("Restore version 1")).toBeInTheDocument()
  expect(rows.queryByText(/cmuxw9|msg_/)).toBeNull()
})

it("shares only when the viewer can write, after confirming", async () => {
  render(<ArtifactViewerPanel />)
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect(screen.getByText("v3 becomes the version that readers see.")).toBeInTheDocument()
  await confirmShare()
  expect(state.share).toHaveBeenCalledWith({ base_version: 3, version: 3 }, expect.anything())
  cleanup()
  state.snapshot.data = snap({ can_write: false, versions: [] })
  render(<ArtifactViewerPanel />)
  expect(screen.queryByRole("button", { name: /Share|Restore|History/ })).toBeNull()
})

it.each([[403, "You can't open this artifact"], [404, "This artifact isn't available"]] as const)("hides the project behind a generic message on %i", async (status, message) => {
  state.snapshot = { data: undefined, isLoading: false, error: err(status, "forbidden"), refetch: vi.fn() }
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(message)).toBeInTheDocument()
  if (status === 404) expect(screen.getByText("Check your workspace or ask the sender for a link you can open.")).toBeVisible()
  expect(screen.queryByText("Launch site")).toBeNull()
})

const comment = (patch: Partial<ArtifactComment>): ArtifactComment => ({ id: "c", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "t", ...patch })
it.each<[Partial<ArtifactComment>, string | null]>([
  [{ status: "pending" }, "Waiting"],
  [{ status: "working" }, "Agent working"],
  [{ status: "answered", answered_version: 5 }, "Done · v5"],
  [{ status: "answered", replies: [{ text: "ok", version: 4 }] }, "Done · v4"],
  [{ status: "needs_clarification" }, "Needs a new selection"],
  [{ replies: [{ text: "ok", version: 6 }] }, "Done · v6"],
  [{ task_id: "t1" }, "Sent to agent"],
  [{}, null],
])("queue chip for %j is %j", (patch, label) => {
  expect(commentQueueChip(comment(patch))?.label ?? null).toBe(label)
})

it("lists the queue, focuses it for target.tab=comments and jumps to the comment's screen", async () => {
  state.target = { slug: "launch", tab: "comments" }
  state.snapshot.data = snap({ comments: [comment({ id: "c1", path: "about.html", text: "Fix the title", status: "working", author: "Ada" })] })
  render(<ArtifactViewerPanel />)
  const queue = screen.getByRole("region", { name: "Comment queue" })
  expect(queue).toHaveFocus()
  expect(within(queue).getByText("Agent working")).toBeInTheDocument()
  expect(within(queue).getByText("Ada · About · “Big idea”")).toBeInTheDocument()
  fireEvent.click(within(queue).getByRole("button", { name: /Fix the title/ }))
  expect(within(screen.getByRole("radiogroup", { name: "Screen" })).getByRole("radio", { name: "About" })).toHaveAttribute("aria-checked", "true")
})

it.each([403, 404])("drops the cached project when a background refresh answers %i: no stale preview after access is lost", async status => {
  state.snapshot = { data: snap(), isLoading: false, error: err(status, "forbidden"), refetch: vi.fn() }
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(status === 403 ? "You can't open this artifact" : "This artifact isn't available")).toBeInTheDocument()
  expect(screen.queryByTitle(/Preview of/)).toBeNull()
  expect(screen.queryByText("Launch site")).toBeNull()
})

it("keeps the last project through a transient refresh failure", async () => {
  state.snapshot = { data: snap(), isLoading: false, error: err(0, "unavailable"), refetch: vi.fn() }
  render(<ArtifactViewerPanel />)
  expect(screen.getByTitle(/Preview of/)).toBeInTheDocument()
  expect(screen.getByText(/Updates paused.*version 3/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(state.snapshot.refetch).toHaveBeenCalledOnce()
})

for (const phase of ["working", "answered"] as const) {
 it(`removes stale delivery Retry for exact authoritative ${phase} task, including a late timeout`, async () => {
  let resolveDispatch!: (ok: boolean) => void
  state.sendToAgent = vi.fn(() => new Promise<boolean>(resolve => { resolveDispatch = resolve }))
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Bolder" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  const saved: ArtifactComment = { id: "cm9", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Bolder", task_id: "t9", status: "pending" }
  await act(async () => { state.comment.mock.calls.at(-1)![1].onSuccess(saved) })
  state.snapshot.data = snap({ comments: [{ ...saved, status: phase }] })
  view.rerender(<ArtifactViewerPanel />)
  await act(async () => { resolveDispatch(false) })
  expect(screen.queryByText(/agent did not start/i)).toBeNull()
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
  expect(state.sendToAgent).toHaveBeenCalledTimes(1)
 })
}

it("keeps a failed pending delivery Retry when another task is answered, then clears only its exact task", async () => {
 state.sendToAgent = vi.fn().mockResolvedValue(false)
 const view = render(<ArtifactViewerPanel />)
 selectHero()
 await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Bolder" } })
 fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
 const saved: ArtifactComment = { id: "cm9", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Bolder", task_id: "t9", status: "pending" }
 await act(async () => { state.comment.mock.calls.at(-1)![1].onSuccess(saved) })
 expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument()
 state.snapshot.data = snap({ comments: [saved, { ...saved, id: "other", task_id: "other-task", status: "answered" }] })
 view.rerender(<ArtifactViewerPanel />)
 expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument()
 state.snapshot.data = snap({ comments: [{ ...saved, status: "answered", answered_version: 4 }] })
 view.rerender(<ArtifactViewerPanel />)
 expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
 expect(state.sendToAgent).toHaveBeenCalledTimes(1)
})

it.each([[true, "App"], [false, "App"]] as const)("labels an app the same with data declared validly or not (%s)", async (valid, label) => {
  try {
    const snapshot = snap()
    snapshot.manifest.files.push({ path: "dashboard.json", media_type: "application/json", content: valid ? '{"schema_version":1,"collections":["sales"]}' : '{}' })
    state.snapshot.data = snapshot
    render(<ArtifactViewerPanel />)
    expect(screen.getByText(label, { exact: true })).toBeInTheDocument()
  } finally { vi.unstubAllEnvs() }
})

it.each([false, undefined])("keeps reader controls inert when can_write is %s", async canWrite => {
  state.snapshot.data = snap({ can_write: canWrite, comments: [comment({ text: "Existing feedback" })] })
  render(<ArtifactViewerPanel />)
  expect(screen.queryByRole("button", { name: "Select" })).toBeNull()
  expect(screen.queryByRole("form", { name: "New comment" })).toBeNull()
  expect(screen.queryByRole("button", { name: "Send to agent" })).toBeNull()
  expect(screen.getByText("Existing feedback")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "History" }))
  expect(screen.getByRole("region", { name: "Version history" })).toBeInTheDocument()
  expect(state.comment).not.toHaveBeenCalled()
})

it("does not invite a read-only reader to select an element in an empty queue", async () => {
  state.snapshot.data = snap({ can_write: false })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText("No comments yet.", { exact: true })).toBeInTheDocument()
  expect(screen.queryByText(/Turn on Select/)).toBeNull()
})

it("retires a lost writer's anchor and selection while preserving the unsent draft", async () => {
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Keep my draft" } })
  const frame = screen.getByTitle(/Preview of/) as HTMLIFrameElement
  state.snapshot.data = snap({ can_write: false })
  view.rerender(<ArtifactViewerPanel />)
  expect(screen.queryByRole("button", { name: "Select" })).toBeNull()
  expect(screen.queryByRole("textbox", { name: "Comment" })).toBeNull()
  act(() => window.dispatchEvent(new MessageEvent("message", { source: frame.contentWindow, data: { type: "crewship-artifact-select", selector: "#hero", quote: "Big idea" } })))
  state.snapshot.data = snap()
  view.rerender(<ArtifactViewerPanel />)
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Keep my draft")
  expect(screen.getByRole("button", { name: "Save comment" })).toBeDisabled()
  expect(screen.getByRole("button", { name: "Send to agent" })).toBeDisabled()
  expect(screen.getByRole("button", { name: "Select" })).toHaveAttribute("aria-pressed", "false")
  expect(state.comment).not.toHaveBeenCalled()
})

it("never dispatches a saved comment callback after write authority has changed", async () => {
  const send = vi.fn().mockResolvedValue(true)
  state.sendToAgent = send
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Preserve pending draft" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  const callbacks = state.comment.mock.calls.at(-1)![1]
  const saved = { id: "pending-comment", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Preserve pending draft" }
  state.snapshot.data = snap({ can_write: false })
  view.rerender(<ArtifactViewerPanel />)
  await act(async () => callbacks.onSuccess(saved))
  expect(send).not.toHaveBeenCalled()
  state.snapshot.data = snap()
  view.rerender(<ArtifactViewerPanel />)
  await act(async () => callbacks.onSuccess(saved))
  expect(send).not.toHaveBeenCalled()
  expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Preserve pending draft")
})

it("removes agent retry mutations when the writer becomes a reader", async () => {
  const send = vi.fn().mockResolvedValue(false)
  state.sendToAgent = send
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Retry later" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  await act(async () => state.comment.mock.calls.at(-1)![1].onSuccess({ id: "saved", version: 3 }))
  expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument()
  state.snapshot.data = snap({ can_write: false })
  view.rerender(<ArtifactViewerPanel />)
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
  expect(send).toHaveBeenCalledTimes(1)
})


it.each([false, true])("fences a pending comment only when refresh loses authority (query error: %s)", async queryError => {
  const send = vi.fn().mockResolvedValue(true)
  state.sendToAgent = send
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Pending refresh" } })
  fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
  const callbacks = state.comment.mock.calls.at(-1)![1]
  // A new ordinary snapshot object and newer private version are not a permission change.
  state.snapshot.data = snap({ latest_version: 4 })
  state.snapshot.error = queryError ? err(0, "unavailable") : null
  view.rerender(<ArtifactViewerPanel />)
  if (queryError) expect(screen.queryByRole("button", { name: "Select" })).toBeNull()
  return act(async () => {
    callbacks.onSuccess({ id: "pending-refresh", version: 3, path: "home.html", selector: "#hero", quote: "Big idea", text: "Pending refresh" })
    if (queryError) expect(send).not.toHaveBeenCalled()
    else expect(send).toHaveBeenCalledTimes(1)
  })
})

it.each([["slides", "typed"], [undefined, "unsupported"]] as const)("routes the selected deck safely with kind %s", async (kind, mode) => {
  try {
    const data = Object.assign(snap(), { artifact_kind: kind })
    data.manifest.files.push({ path: "deck.json", media_type: "application/json", content: '{"schema_version":1,"order":["intro"]}' })
    state.snapshot.data = data
    render(<ArtifactViewerPanel />)
    if (mode === "typed") {
      expect(screen.getByText("Typed slides preview")).toBeInTheDocument()
      expect(screen.getByText("Slides", { exact: true })).toBeInTheDocument()
      expect(screen.queryByTitle(/Preview of/)).toBeNull()
    } else {
      // Still legible: its pages, inert, under the reason.
      expect(screen.getByText(/This Slides format is unsupported/)).toBeInTheDocument()
      expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
    }
  } finally { vi.unstubAllEnvs() }
})

it("shows ambiguous deck and dashboard source as plain pages, in neither typed preview", async () => {
  try {
    const data = Object.assign(snap(), { artifact_kind: "slides" })
    data.manifest.files.push({ path: "deck.json", media_type: "application/json", content: '{}' }, { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["sales"]}' })
    state.snapshot.data = data
    render(<ArtifactViewerPanel />)
    expect(screen.getByText(/This Slides format is unsupported/)).toBeInTheDocument()
    expect(screen.queryByText("Typed slides preview")).toBeNull()
    expect(screen.queryByText("Bound dashboard")).toBeNull()
    expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
  } finally { vi.unstubAllEnvs() }
})

function retrySnapshot(): ArtifactProjectSnapshot {
 return snap({origin:{chat_id:"origin-chat",agent_id:"origin-agent"},comments:[{id:"waiting-c1",task_id:"waiting-t1",author:"user-me",version:3,path:"home.html",selector:"#hero",quote:"Big idea",text:"Saved busy comment",status:"pending",delivery_retryable:true}]})
}

it("recovers an exact persisted Waiting task after close/reopen without creating another comment", async()=>{
 state.snapshot.data=retrySnapshot()
 state.snapshot.refetch.mockResolvedValue({data:retrySnapshot(),error:null})
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 const view=render(<ArtifactViewerPanel />)
 expect(screen.getByRole("button",{name:"Retry"})).toBeInTheDocument()
 state.target=null;view.rerender(<ArtifactViewerPanel />)
 state.target={slug:"launch"};view.rerender(<ArtifactViewerPanel />)
 await act(async()=>fireEvent.click(screen.getByRole("button",{name:"Retry"})))
 expect(state.snapshot.refetch).toHaveBeenCalledTimes(1)
 expect(state.sendToAgent).toHaveBeenCalledWith({pageId:"p1",comment:retrySnapshot().comments[0]})
 expect(state.comment).not.toHaveBeenCalled()
 expect(screen.queryByRole("button",{name:"Retry"})).toBeNull()
})

it.each(["accepted", "missing eligibility", "claimed", "new head", "changed origin", "lost write", "lost send", "missing send"])("fresh Retry read fences %s without another dispatch", async change=>{
 state.snapshot.data=retrySnapshot()
 const fresh=retrySnapshot()
 if(change==="accepted")fresh.comments[0].delivery_retryable=false
 if(change==="missing eligibility")delete fresh.comments[0].delivery_retryable
 if(change==="claimed"){fresh.comments[0].status="working";fresh.comments[0].delivery_retryable=false}
 if(change==="new head")fresh.latest_version=4
 if(change==="changed origin")fresh.origin={chat_id:"different-chat",agent_id:"origin-agent"}
 if(change==="lost write")fresh.can_write=false
 if(change==="lost send")fresh.can_send_to_agent=false
 if(change==="missing send")delete fresh.can_send_to_agent
 state.snapshot.refetch.mockResolvedValue({data:fresh,error:null})
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 render(<ArtifactViewerPanel />)
 await act(async()=>fireEvent.click(screen.getByRole("button",{name:"Retry"})))
 expect(state.sendToAgent).not.toHaveBeenCalled()
 expect(state.comment).not.toHaveBeenCalled()
})

it("fences a late Retry refresh after Page rescope",async()=>{
 state.snapshot.data=retrySnapshot()
 let settle!: (value:unknown)=>void
 state.snapshot.refetch.mockImplementation(()=>new Promise(resolve=>{settle=resolve}))
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 const view=render(<ArtifactViewerPanel />)
 fireEvent.click(screen.getByRole("button",{name:"Retry"}))
 state.target={slug:"other"};view.rerender(<ArtifactViewerPanel />)
 await act(async()=>settle({data:retrySnapshot(),error:null}))
 expect(state.sendToAgent).not.toHaveBeenCalled()
})

it("disables a duplicate Retry click while its fresh delivery read is pending",async()=>{
 state.snapshot.data=retrySnapshot()
 let settle!: (value:unknown)=>void
 state.snapshot.refetch.mockImplementation(()=>new Promise(resolve=>{settle=resolve}))
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 render(<ArtifactViewerPanel />)
 const button=screen.getByRole("button",{name:"Retry"})
 fireEvent.click(button)
 expect(button).toBeDisabled()
 fireEvent.click(button)
 expect(state.snapshot.refetch).toHaveBeenCalledTimes(1)
 await act(async()=>settle({data:retrySnapshot(),error:null}))
 expect(state.sendToAgent).toHaveBeenCalledTimes(1)
 expect(state.comment).not.toHaveBeenCalled()
})

 it("fences a late Retry refresh across a human identity change on the same Page",async()=>{
 state.snapshot.data=retrySnapshot()
 let settle!: (value:unknown)=>void
 state.snapshot.refetch.mockImplementation(()=>new Promise(resolve=>{settle=resolve}))
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 const view=render(<ArtifactViewerPanel />)
 fireEvent.click(screen.getByRole("button",{name:"Retry"}))
 state.userId="different-human"
 view.rerender(<ArtifactViewerPanel />)
 await act(async()=>settle({data:retrySnapshot(),error:null}))
 expect(state.sendToAgent).not.toHaveBeenCalled()
 })

it("restores usable Retry after write authority leaves and returns during an old refresh",async()=>{
 state.snapshot.data=retrySnapshot()
 const reads: ((value:unknown)=>void)[]=[]
 state.snapshot.refetch.mockImplementation(()=>new Promise(resolve=>reads.push(resolve)))
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 const view=render(<ArtifactViewerPanel />)
 fireEvent.click(screen.getByRole("button",{name:"Retry"}))
 state.snapshot.data={...retrySnapshot(),can_write:false};view.rerender(<ArtifactViewerPanel />)
 state.snapshot.data=retrySnapshot();view.rerender(<ArtifactViewerPanel />)
 const renewed=screen.getByRole("button",{name:"Retry"})
 expect(renewed).toBeEnabled()
 fireEvent.click(renewed)
 expect(reads).toHaveLength(2)
 await act(async()=>reads[0]({data:retrySnapshot(),error:null}))
 expect(screen.getByRole("button",{name:"Retry"})).toBeDisabled()
 expect(state.sendToAgent).not.toHaveBeenCalled()
 await act(async()=>reads[1]({data:retrySnapshot(),error:null}))
 expect(state.sendToAgent).toHaveBeenCalledTimes(1)
})

it.each(["another-origin",null])("fences an old Retry refresh after origin changes to %s",async next=>{
 state.snapshot.data=retrySnapshot()
 let settle!: (value:unknown)=>void
 state.snapshot.refetch.mockImplementation(()=>new Promise(resolve=>{settle=resolve}))
 state.sendToAgent=vi.fn().mockResolvedValue(true)
 const view=render(<ArtifactViewerPanel />)
 fireEvent.click(screen.getByRole("button",{name:"Retry"}))
 state.snapshot.data={...retrySnapshot(),origin:next?{chat_id:next,agent_id:"origin-agent"}:null}
 view.rerender(<ArtifactViewerPanel />)
 await act(async()=>settle({data:retrySnapshot(),error:null}))
 expect(state.sendToAgent).not.toHaveBeenCalled()
})

it.each([false,undefined,"true"])("withholds owner actions from an editor when capabilities are %s", async cap =>{
 state.snapshot.data=snap({can_share:cap,can_restore:cap,can_send_to_agent:cap} as unknown as Partial<ArtifactProjectSnapshot>)
 render(<ArtifactViewerPanel />)
 fireEvent.click(screen.getByRole("button",{name:"History"}))
 expect(screen.queryAllByRole("button",{name:/Share|Restore as new version/})).toHaveLength(0)
 selectHero();await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox",{name:"Comment"}),{target:{value:"Feedback"}})
 expect(screen.queryByRole("button",{name:"Send to agent"})).toBeNull()
 fireEvent.submit(screen.getByRole("form",{name:"New comment"}))
 expect(state.comment).toHaveBeenCalledWith(expect.objectContaining({send_to_agent:false}),expect.anything())
})
it("retires an acknowledged agent comment when send permission changes while Edit remains",async()=>{
 const send=vi.fn().mockResolvedValue(true);state.sendToAgent=send
 const view=render(<ArtifactViewerPanel />)
 selectHero();await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox",{name:"Comment"}),{target:{value:"Feedback"}})
 fireEvent.click(screen.getByRole("button",{name:"Send to agent"}))
 const success=state.comment.mock.calls[0][1].onSuccess
 state.snapshot.data=snap({can_send_to_agent:false});view.rerender(<ArtifactViewerPanel />)
 await act(async()=>success(comment({task_id:"task"})))
 expect(send).not.toHaveBeenCalled()
})
it("opens the source editor inside the artifact's frame, never on /pages", () =>{
 render(<ArtifactViewerPanel variant="library" />)
 expect(screen.getByRole("link",{name:"Edit source"})).toHaveAttribute("href","/artifacts/p1?workspace_id=ws1&edit=1")
})
it("offers only editors an unpinned source editor link at the artifact's ID, whatever its slug", async () =>{
 state.target={slug:"a/b ?&"}
 render(<ArtifactViewerPanel variant="library" />)
 expect(screen.getByRole("link",{name:"Edit source"})).toHaveAttribute("href","/artifacts/p1?workspace_id=ws1&edit=1")
 cleanup();state.snapshot.data=snap({can_write:false});render(<ArtifactViewerPanel variant="library" />)
 expect(screen.queryByRole("link",{name:"Edit source"})).toBeNull()
})

it("offers an unsent comment back after the browser was killed, only to the same person", async () => {
  const disk = new Map<string,string>()
  setArtifactDraftStore({
  capture: async () => [], removeCaptured: async rows => { for(const row of rows) disk.delete(JSON.stringify(row.row)) },
    get: async key => disk.get(JSON.stringify(key)),
    put: async (key, text) => { disk.set(JSON.stringify(key), text) },
    delete: async key => { disk.delete(JSON.stringify(key)) },
    purge: async keep => { for (const key of [...disk.keys()]) if (keep === null || JSON.parse(key)[0] !== keep) disk.delete(key) },
  })
  vi.mocked(localStorage.setItem).mockClear()
  try {
    const first = render(<ArtifactViewerPanel />)
    selectHero()
    await waitFor(()=>expect(screen.getByRole("textbox",{name:"Comment"})).not.toBeDisabled()); fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Typed before the crash" } })
    await waitFor(() => expect(disk.get(JSON.stringify(["user-me", "artifact-viewer-comment", "ws1", "p1"]))).toBe("Typed before the crash"))
    expect(localStorage.setItem).not.toHaveBeenCalled()
    first.unmount()
    render(<ArtifactViewerPanel />)
    selectHero()
    await waitFor(() => expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("Typed before the crash"))
    cleanup()
    state.userId = "someone-else"
    render(<ArtifactViewerPanel />)
    selectHero()
    await act(async () => {})
    expect(screen.getByRole("textbox", { name: "Comment" })).toHaveValue("")
    // Sign-out deletes the draft for the next person on this browser.
    await purgeOtherArtifactDrafts(null)
    expect(disk.size).toBe(0)
  } finally { setArtifactDraftStore(undefined) }
})

it.each([undefined, "library"] as const)("lets a Comment-level reader leave plain feedback on the shared version (variant %s)", async variant => {
  state.snapshot.data = snap({ can_write: false, can_share: false, can_restore: false, can_send_to_agent: false, can_comment: true, latest_version: 2, shared_version: 2, manifest: { ...snap().manifest, version: 2 } })
  render(<ArtifactViewerPanel variant={variant} />)
  selectHero()
  await waitFor(() => expect(screen.getByRole("textbox", { name: "Comment" })).not.toBeDisabled())
  fireEvent.change(screen.getByRole("textbox", { name: "Comment" }), { target: { value: "Reader feedback" } })
  expect(screen.queryByRole("button", { name: "Send to agent" })).toBeNull()
  expect(screen.queryByRole("button", { name: "Add to queue" })).toBeNull()
  expect(screen.queryByRole("link", { name: "Edit source" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Save comment" }))
  expect(state.comment).toHaveBeenCalledWith(
    { version: 2, path: "home.html", selector: "#hero", quote: "Big idea", text: "Reader feedback", send_to_agent: false },
    expect.anything(),
  )
})

it("retires a reader's selection when the Comment grant is lost", () => {
  state.snapshot.data = snap({ can_write: false, can_send_to_agent: false, can_comment: true })
  const view = render(<ArtifactViewerPanel />)
  selectHero()
  state.snapshot.data = snap({ can_write: false, can_send_to_agent: false, can_comment: false })
  view.rerender(<ArtifactViewerPanel />)
  expect(screen.queryByRole("button", { name: "Select" })).toBeNull()
  expect(screen.queryByRole("form", { name: "New comment" })).toBeNull()
})

it("links the chat viewer, not the library detail, to the artifact's own address in Artifacts", () => {
  render(<ArtifactViewerPanel />)
  expect(screen.getByRole("link", { name: /Open in Artifacts/ }).getAttribute("href")).toBe("/artifacts/p1?workspace_id=ws1")
  cleanup()
  render(<ArtifactViewerPanel variant="library" />)
  expect(screen.queryByRole("link", { name: /Open in Artifacts/ })).toBeNull()
})

it.each([
  // An App without shared data needs no dashboard.json.
  ['{"schema_version":1}', undefined, "The server did not enable interactive preview"],
  ['{"schema_version":1}', '{"schema_version":2}', "invalid dashboard.json"],
  ['{"schema_version":2}', undefined, "invalid interactive.json"],
  ['{"schema_version":1,"schema_version":1}', undefined, "invalid interactive.json"],
])("explains why %s with dashboard.json %s stays a static view", (content, dashboard, reason) => {
  const snapshot = snap()
  if (dashboard) snapshot.manifest.files.push({ path: "dashboard.json", media_type: "application/json", content: dashboard })
  snapshot.manifest.files.push({ path: "interactive.json", media_type: "application/json", content })
  state.snapshot.data = snapshot
  render(<ArtifactViewerPanel />)
  expect(screen.queryByText(/Interactive runtime/)).toBeNull()
  expect(screen.getByText(/This is a static view: the app.s own code can.t run here/)).toHaveTextContent(reason)
  expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
})

it("shows an interactive App's own screens when its code cannot run, without reading Dashboard data", () => {
  const snapshot = snap()
  snapshot.manifest.files.push({ path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' }, { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["sales"]}' })
  state.snapshot.data = snapshot
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(/This is a static view: the app.s own code can.t run here/)).toBeInTheDocument()
  expect(screen.queryByText("Bound dashboard")).toBeNull()
  expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
})

it("never runs the code of an App that only has Dashboard data on, and says so", () => {
  const snapshot = snap()
  snapshot.manifest.files.find(file => file.path === "home.html")!.content += "<script>window.authorRan=true</script>"
  state.snapshot.data = snapshot
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(/This is a static view/)).toBeInTheDocument()
  expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc", expect.stringMatching(/^<!doctype html><meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'nonce-/))
})

it("shows the static view and the sentence in a browser that cannot run Apps", () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Version/19.0 Safari/605.1.15")
  state.snapshot.data = Object.assign(snap(), { interactive: { runtime_url: "https://pages.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["votes"] } })
  render(<ArtifactViewerPanel />)
  expect(screen.queryByText(/Interactive runtime/)).toBeNull()
  expect(screen.getByText(/This is a static view/)).toHaveTextContent("desktop Chrome or Edge")
  expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
})

it("runs an interactive artifact only when the server advertises its runtime, and keeps Select on the inert preview", async () => {
  state.snapshot.data = Object.assign(snap(), { interactive: { runtime_url: "https://pages.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["votes"] } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(/Interactive runtime canWrite=true/)).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Select" }))
  expect(screen.queryByText(/Interactive runtime/)).toBeNull()
  expect(screen.getByTitle(/Preview of/)).toHaveAttribute("srcdoc")
})

it("gives a reader of an interactive artifact a read-only broker", async () => {
  state.snapshot.data = Object.assign(snap({ can_write: false }), { interactive: { runtime_url: "https://pages.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["votes"] } })
  render(<ArtifactViewerPanel />)
  expect(screen.getByText(/Interactive runtime canWrite=false/)).toBeInTheDocument()
})

// The wire body of GET /api/v1/pages/{slug}/artifact exactly as the Go server
// encodes artifactProjectSnapshotResponse with artifact_interactive on (field
// order and extra keys included), so the real parser is what is under test.
const SERVER_INTERACTIVE_SNAPSHOT = `{"interactive":{"runtime_url":"http://127.0.0.1:18620/api/v1/pages/runtime/bootstrap","development_same_origin":false,"collections":["votes"]},"page_id":"cmvx368b704a92cd67b2e","name":"Lunch poll","slug":"lunch-poll","origin":null,"enabled":true,"can_comment":true,"can_share":true,"can_restore":true,"can_send_to_agent":false,"can_write":true,"latest_version":1,"shared_version":0,"manifest":{"created_at":"2026-11-07T15:02:11.900739637Z","entrypoint":"index.html","files":[{"path":"dashboard.json","content":"{\\"schema_version\\":1,\\"collections\\":[\\"votes\\"]}","media_type":"application/json"},{"path":"index.html","content":"\\u003ch1 id=\\"artifact-title\\"\\u003eLunch poll\\u003c/h1\\u003e\\u003cscript\\u003ecrewship.data.get(\\"votes\\")\\u003c/script\\u003e","media_type":"text/html"},{"path":"interactive.json","content":"{\\"schema_version\\":1}","media_type":"application/json"}],"message":"","restored_from":0,"version":1},"versions":[{"actor":"test-user-id","created_at":"2026-11-07T15:02:11.900739637Z","entrypoint":"index.html","message":"","restored_from":0,"version":1}],"quota":{"used_bytes":741,"limit_bytes":268435456,"warning":false,"retention":"keep-all","level":"none","storage_level":"none"},"comments":[],"retention_preview":{"policy":"recent-14d-then-daily","recent_days":14,"dry_run":true,"evaluated_at":"2026-11-07T15:02:12Z","total":1,"retained":1,"would_thin":[]}}`

it("keeps the server's interactive runtime through the real parser and runs the artifact (#4720 walk)", async () => {
  try {
    const parsed = parseArtifactProject(JSON.parse(SERVER_INTERACTIVE_SNAPSHOT))
    expect(parsed?.interactive).toEqual({ runtime_url: "http://127.0.0.1:18620/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["votes"] })
    state.snapshot.data = parsed
    render(<ArtifactViewerPanel />)
    expect(screen.getByText(/Interactive runtime canWrite=true v1/)).toBeInTheDocument()
    expect(screen.queryByText("Bound dashboard")).toBeNull()
  } finally { vi.unstubAllEnvs() }
})

it.each([
  [true, true],
  [undefined, false],
  ["true", false],
] as const)("admits viewer filters only for the wire declaration true (%s)", (declaration, enabled) => {
  try {
    const wire = JSON.parse(SERVER_INTERACTIVE_SNAPSHOT)
    wire.interactive.viewer_filters = declaration
    state.snapshot.data = parseArtifactProject(wire)
    render(<ArtifactViewerPanel />)
    expect(screen.getByText(/Interactive runtime/)).toHaveAttribute("data-viewer-filters", String(enabled))
  } finally { vi.unstubAllEnvs() }
})

it("draws what the entry point names, never HTML that lies beside app.json", async () => {
  const app = { path: "app.json", media_type: "application/json", content: `{"schema_version":1,"title":"Houses","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}` }
  const show = (entrypoint: string, ...files: ReturnType<typeof html>[]) => {
    state.target = { slug: "launch" } as ArtifactViewerTarget
    state.snapshot.data = snap({ manifest: { version: 3, entrypoint, files } })
    return render(<ArtifactViewerPanel variant="pane" />)
  }
  const { container } = show("app.json", app)
  expect(await screen.findByText("App Houses")).toBeInTheDocument()
  expect(container.querySelector("iframe")).toBeNull()
  cleanup()
  // Two descriptions are refused; the HTML is still not shown.
  const both = show("app.json", app, html("index.html"))
  expect(await screen.findByText("App refused")).toBeInTheDocument()
  expect(both.container.querySelector("iframe")).toBeNull()
  cleanup()
  // An HTML App may carry a file of that name for itself.
  const own = show("index.html", app, html("index.html"))
  await waitFor(() => expect(own.container.querySelector("iframe")).not.toBeNull())
  expect(screen.queryByText(/^App (Houses|refused)$/)).toBeNull()
})

it("opens a stored comment that is slow to read without a word, for its own author only", async () => {
  vi.useFakeTimers()
  const mine = JSON.stringify(["author", "artifact-viewer-comment", "ws1", "p1"])
  const disk = new Map([[mine, "Stored comment"]])
  let slow = true
  setArtifactDraftStore({
    capture: async () => [], removeCaptured: async () => {},
    get: async row => { if (slow) throw new Error("too slow"); return disk.get(JSON.stringify(row)) },
    put: async (row, text) => { disk.set(JSON.stringify(row), text) },
    delete: async row => { disk.delete(JSON.stringify(row)) }, purge: async () => { disk.clear() },
  })
  const wait = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const signIn = async (person: string) => { state.userId = person; await suspendOtherArtifactDrafts(person) }
  const box = () => screen.getByRole("textbox", { name: "Comment" })
  const words = /You can't write a comment here yet/
  try {
    await signIn("author")
    const view = render(<ArtifactViewerPanel />)
    await wait(3_000)
    expect(screen.queryByText(/could not be opened|write a comment here yet/)).toBeNull()
    selectHero()
    expect(box()).toBeDisabled()
    await wait(28_000)
    expect(screen.getByText(words)).toBeInTheDocument()
    expect(box()).toBeDisabled()
    // Back to an earlier project before the next one was read: locked again, and its own text comes.
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    slow = false; await wait(0)
    expect(box()).toHaveValue("Stored comment")
    slow = true
    for (const page of ["p2", "p1"]) { state.snapshot.data = snap({ page_id: page }); view.rerender(<ArtifactViewerPanel />); await wait(0) }
    expect(box()).toBeDisabled()
    expect(box()).toHaveValue("")
    await wait(31_000)
    expect(screen.getByText(words)).toBeInTheDocument()
    // Someone else signs in while the read is still being repeated.
    await signIn("next-person")
    view.rerender(<ArtifactViewerPanel />)
    expect(screen.queryByText(words)).toBeNull()
    slow = false
    await wait(30_000)
    view.unmount()
    const next = render(<ArtifactViewerPanel />)
    await wait(1_000)
    selectHero()
    expect(box()).toHaveValue("")
    await signIn("author")
    next.unmount()
    render(<ArtifactViewerPanel />)
    await wait(1_000)
    expect(box()).toHaveValue("Stored comment")
    expect([...disk]).toEqual([[mine, "Stored comment"]])
  } finally { setArtifactDraftStore(undefined); vi.useRealTimers(); await suspendOtherArtifactDrafts("user-me") }
})

it("a person who cannot comment is not told about comment drafts", async () => {
  vi.useFakeTimers()
  const get = vi.fn(async () => { throw new Error("too slow") })
  setArtifactDraftStore({ capture: async () => [], removeCaptured: async () => {}, get, put: async () => {}, delete: async () => {}, purge: async () => {} })
  state.snapshot.data = snap({ can_write: false, can_comment: false, can_send_to_agent: false })
  try {
    render(<ArtifactViewerPanel />)
    await act(async () => { await vi.advanceTimersByTimeAsync(31_000) })
    expect(screen.queryByText(/write a comment here yet/)).toBeNull()
    expect(get).not.toHaveBeenCalled()
  } finally { setArtifactDraftStore(undefined); vi.useRealTimers() }
})
