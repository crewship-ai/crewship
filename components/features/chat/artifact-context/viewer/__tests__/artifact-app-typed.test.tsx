import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ArtifactProject } from "@/components/features/pages/artifact-project"
import { INTERACTIVE_READY, INTERACTIVE_TYPED } from "@/lib/pages/interactive-artifact"
import { forgetDrafts } from "@/lib/pages/app-kit/form"
import { ArtifactViewerProvider } from "../../projects/artifact-viewer-context"
import { ArtifactViewerPanel } from "../artifact-viewer-panel"
import deck from "@/testdata/artifact-slides-projection.json"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: request, tryRefresh: async () => "ok" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "owner" } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => ({ ready: false }) }))
vi.mock("../../projects/client", async original => ({ ...await original<object>(), fetchShareContents: async () => ({ source: [], files: [], live: false, notPictures: [] }) }))
vi.mock("@/lib/local-draft-seal", () => ({
  createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
  forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))

let latest = 2
let shares: { version: number }[] = []
let own = false
/** Slides, or a page with data. */
let plain: "slides" | "data" | null = null
/** The read of this version is answered only when the test lets it. */
let hold: { version: number; until: Promise<void> } | null = null
beforeEach(() => {
  latest = 2
  shares = []
  own = false
  plain = hold = null
  forgetDrafts()
  request.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url === "/api/auth/session") return Response.json({ user: { id: "owner" } })
    if (url.includes("/artifacts/availability?")) return Response.json({ enabled: true, dashboards: true })
    if (hold && /\/artifact\/(slides|data\/rows)\?/.test(url) && url.includes(`version=${hold.version}`)) await hold.until
    if (url.includes("/artifact/slides?")) return Response.json({ ...deck, deck: { ...deck.deck, deck_id: "weekly-id" } })
    if (url.includes("/artifact/data/rows?")) return Response.json({ collection: "rows", code_version: Number(new URL(url, "http://x").searchParams.get("version")), documents: [] })
    if (url.includes("/artifact/share")) {
      const body = JSON.parse(String(init?.body))
      if (body.dry_run) return Response.json({ ends_private: false, version: body.version, latest_version: body.base_version, subjects: [], withheld_crews: false, withheld_can_edit: false, folder_agents: "none", public_links: [], client_links: [], keep_public_links: false, keep_client_links: false })
      shares.push(body); return Response.json({ shared_version: 3 }) }
    if (!/^\/api\/v1\/pages\/(weekly|%40weekly-id)\/artifact\?/.test(url)) return Response.json({}, { status: 404 })
    return Response.json({
      page_id: "weekly-id", slug: "weekly", name: "Weekly", latest_version: latest, shared_version: 0,
      can_write: true, can_share: true, can_restore: false, comments: [], quota: { used_bytes: 1, limit_bytes: 100 },
      ...(own && { interactive: { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: [] } }),
      versions: Array.from({ length: latest }, (_, index) => ({ version: index + 1, actor: "agent:a1:msg_1", message: "", created_at: "2026-12-26T00:00:00Z" })),
      ...(plain === "slides" && { artifact_kind: "slides" }),
      manifest: plain ? { version: latest, entrypoint: plain === "slides" ? "slides/intro.html" : "index.html", files: plain === "slides" ? [
        { path: "deck.json", media_type: "application/json", content: `{"schema_version":1}` }, { path: "slides/intro.html", media_type: "text/html", content: "<h1>Intro</h1>" }, { path: "slides/details.html", media_type: "text/html", content: "<h1>Details</h1>" },
      ] : [{ path: "index.html", media_type: "text/html", content: `<h1>Page ${latest}</h1>` }, { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["rows"]}` }] }
        : own ? { version: latest, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: `<input><script>${latest}</script>` }, { path: "interactive.json", media_type: "application/json", content: `{"schema_version":1}` }] } : { version: latest, entrypoint: "app.json", files: [
        { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "Work", screens: [{ id: "week", title: "Week", blocks: [
          { id: "intro", type: "text", content: [{ paragraph: `Schedule ${latest}` }] },
          { id: "visit", type: "form", title: "New visit", collection: "rows", submit: "Save visit", fields: [{ name: "house", label: "House", kind: "text" }] },
        ] }] }) },
        { path: "dashboard.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, collections: ["rows"] }) },
      ] },
    })
  })
})
afterEach(() => { cleanup(); request.mockReset(); vi.restoreAllMocks(); localStorage.clear() })

it.each([
  ["the viewer", () => <ArtifactViewerProvider workspaceId="team" target={{ slug: "weekly" }}><ArtifactViewerPanel variant="library" /></ArtifactViewerProvider>],
  ["the App's own page", () => <ArtifactProject workspaceId="team" slug="weekly" />],
])("keeps what is typed in %s when the agent saves a new version", async (_, App) => {
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  const field = await screen.findByLabelText("House", {}, { timeout: 5000 })
  const publish = async () => { latest++; await act(async () => { await client.invalidateQueries() }) }
  await publish()
  await screen.findByText("Schedule 3")
  fireEvent.change(field, { target: { value: "Lake" } })
  await publish()
  const show = await screen.findByRole("button", { name: "Show" })
  expect(screen.getByText("Schedule 3")).toBeVisible()
  expect(screen.getByLabelText("House")).toBe(field)
  fireEvent.click(show)
  await waitFor(() => expect(screen.getByText("Schedule 4")).toBeVisible())
  expect(screen.getByLabelText("House")).toHaveValue("Lake")
})

const HOST = { readOnly: false, versionHref: () => "" }
const places: [string, () => React.ReactNode, RegExp][] = [
  ["the viewer", () => <ArtifactViewerProvider workspaceId="team" target={{ slug: "weekly" }}><ArtifactViewerPanel variant="library" /></ArtifactViewerProvider>, /^Share$/],
  ["the App's own page", () => <ArtifactProject workspaceId="team" slug="weekly" hosted={HOST} />, /^Share version/],
]
async function shareNow(button: RegExp, version: number) {
  fireEvent.click(screen.getByRole("button", { name: button }))
  expect(await screen.findByText(`v${version} becomes the version that readers see.`)).toBeVisible()
  const share = screen.getByRole("button", { name: `Share v${version}` })
  await waitFor(() => expect(share).toBeEnabled())
  fireEvent.click(share)
  await waitFor(() => expect(shares).toMatchObject([{ version }]))
}

it.each(places)("shares the version on screen in %s, not the one that waits", async (_, App, button) => {
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  fireEvent.change(await screen.findByLabelText("House", {}, { timeout: 5000 }), { target: { value: "Lake" } })
  latest = 3
  await act(async () => { await client.invalidateQueries() })
  await screen.findByRole("button", { name: "Show" })
  await shareNow(button, 2)
})

it.each(places)("takes the question about sharing back in %s when another version comes on screen", async (_, App, button) => {
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  await screen.findByText("Schedule 2", {}, { timeout: 5000 })
  fireEvent.click(screen.getByRole("button", { name: button }))
  expect(await screen.findByText(/v2 becomes the version that readers see/)).toBeVisible()
  latest = 3
  await act(async () => { await client.invalidateQueries() })
  await screen.findByText("Schedule 3")
  await waitFor(() => expect(screen.queryByText(/becomes the version that readers see/)).toBeNull())
  await shareNow(button, 3)
})

/** Loads the frame of an App with its own code; `ready` is the App saying that it is drawn. */
async function connect(frame: HTMLIFrameElement) {
  const post = vi.fn()
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
  fireEvent.load(frame)
  await waitFor(() => expect(post).toHaveBeenCalled())
  const port: MessagePort = post.mock.calls[0][2][0]
  return { port, ready: async () => { port.postMessage({ type: INTERACTIVE_READY }); await waitFor(() => expect(frame.style.opacity).toBe("1")) } }
}
async function openOwn(App: () => React.ReactNode) {
  own = true
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Mozilla/5.0 (X11; Linux x86_64) Chrome/130.0 Safari/537.36")
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  const frame = await waitFor(() => { const found = document.querySelector("iframe"); expect(found).not.toBeNull(); return found! }, { timeout: 5000 })
  const app = await connect(frame)
  await app.ready()
  return { ...app, frame, publish: async () => { latest = 3; await act(async () => { await client.invalidateQueries() }) } }
}

it.each(places)("does the same in %s for an App with its own code", async (_, App, button) => {
  const app = await openOwn(App)
  app.port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
  await act(async () => { await new Promise(done => setTimeout(done, 20)) })
  await app.publish()
  await screen.findByRole("button", { name: "Show" })
  await shareNow(button, 2)
  app.port.close()
})

it.each(places.flatMap(([where, App, button]) => [true, false].map(typed => ({ where, App, button, typed, how: typed ? "after Show" : "with nothing typed" }))))("shares the version still on screen in $where until the next one is drawn, $how", async ({ App, button, typed }) => {
  const app = await openOwn(App)
  if (typed) {
    app.port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
    await act(async () => { await new Promise(done => setTimeout(done, 20)) })
  }
  await app.publish()
  if (typed) fireEvent.click(await screen.findByRole("button", { name: "Show" }))
  const frames = await waitFor(() => { const found = document.querySelectorAll("iframe"); expect(found).toHaveLength(2); return found })
  expect(frames[0]).toBe(app.frame)
  await shareNow(button, 2)
  // Drawn, so from now on it is the one that is shared.
  shares = []
  const next = await connect(frames[1])
  await next.ready()
  await waitFor(() => expect(document.querySelectorAll("iframe")).toHaveLength(1))
  await waitFor(() => expect(screen.queryByText(/becomes the version that readers see/)).toBeNull())
  await shareNow(button, 3)
  app.port.close(); next.port.close()
})

it.each(places.flatMap(([where, App, button]) => (["slides", "data"] as const).map(kind => ({ where, App, button, kind }))))("shares the version still on screen in $where while the next one of $kind loads", async ({ App, button, kind }) => {
  plain = kind
  Object.defineProperty(document, "fonts", { configurable: true, value: { load: async () => [{ family: "Go Regular" }], ready: Promise.resolve() } })
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  const page = () => [...document.querySelectorAll("iframe")].filter(frame => frame.style.opacity === "1").at(-1)?.srcdoc ?? ""
  if (kind === "slides") await screen.findByRole("button", { name: "Present" }, { timeout: 5000 })
  else { await waitFor(() => expect(page()).toContain("Page 2"), { timeout: 5000 }); fireEvent.load(document.querySelector("iframe")!); await act(async () => { await new Promise(done => setTimeout(done, 80)) }) }
  let release = () => {}
  hold = { version: 3, until: new Promise(done => { release = done }) }
  latest = 3
  await act(async () => { void client.invalidateQueries(); await new Promise(done => setTimeout(done, 50)) })
  await waitFor(() => expect(request.mock.calls.some(([url]) => /\/artifact\/(slides|data\/rows)\?/.test(url) && url.includes("version=3"))).toBe(true))
  if (kind === "slides") expect(screen.getByRole("button", { name: "Present" })).toBeVisible(); else expect(page()).toContain("Page 2")
  await shareNow(button, 2)
  shares = []
  await act(async () => { release(); await new Promise(done => setTimeout(done, 50)) })
  if (kind === "slides") await waitFor(() => expect(screen.getByRole("button", { name: "Download PDF" })).toBeEnabled())
  else { await waitFor(() => expect(document.querySelector("iframe:last-of-type")).not.toBeNull()); const frame = [...document.querySelectorAll("iframe")].at(-1)!; fireEvent.load(frame); await waitFor(() => expect(document.querySelectorAll("iframe")).toHaveLength(1)); expect(page()).toContain("Page 3") }
  await waitFor(() => expect(screen.queryByText(/becomes the version that readers see/)).toBeNull())
  await shareNow(button, 3)
})
