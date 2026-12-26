import { act, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { INTERACTIVE_READY, INTERACTIVE_REQUEST, INTERACTIVE_RESPONSE, INTERACTIVE_TYPED } from "@/lib/pages/interactive-artifact"
import { viewerPrefsKey } from "@/lib/pages/viewer-prefs"
import { ArtifactInteractivePreview } from "../artifact-interactive-preview"

const state = vi.hoisted(() => ({ user: { id: "alice", name: "Alice" } as { id: string; name: string } | null, send: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: state.user ? { user: state.user } : null }) }))
vi.mock("@/lib/api-fetch", () => ({ AUTH_EVENT: "auth:session-expired", apiFetch: (...args: unknown[]) => state.send(...args) }))

const files = [{ path: "index.html", media_type: "text/html", content: "<p id=x>Poll</p><script>crewship.data.get('votes')</script>" }]
const runtime = { runtime_url: "https://pages.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["votes"] }
const props = { workspaceId: "ws", pageId: "pg", codeVersion: 2, files, path: "index.html", title: "Preview of Poll", runtime, canWrite: true }
const agent = navigator.userAgent
beforeEach(() => {
  state.user = { id: "alice", name: "Alice" }
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: "Mozilla/5.0 (X11; Linux x86_64) Chrome/130.0 Safari/537.36" })
})
afterEach(() => Object.defineProperty(navigator, "userAgent", { configurable: true, value: agent }))

it("loads the separate-site runtime in an opaque sandbox, never the author HTML as srcdoc", () => {
  render(<ArtifactInteractivePreview {...props} />)
  const frame = screen.getByTitle("Preview of Poll") as HTMLIFrameElement
  expect(frame.getAttribute("src")).toBe(runtime.runtime_url)
  expect(frame.getAttribute("sandbox")).toBe("allow-scripts")
  expect(frame.hasAttribute("srcdoc")).toBe(false)
  expect(frame.getAttribute("referrerpolicy")).toBe("no-referrer")
  expect(document.body.innerHTML).not.toContain("crewship.data.get")
})

it("hands the private port to the first load only and stops on navigation", () => {
  render(<ArtifactInteractivePreview {...props} />)
  const frame = screen.getByTitle("Preview of Poll") as HTMLIFrameElement
  const post = vi.fn()
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
  fireEvent.load(frame)
  expect(post).toHaveBeenCalledTimes(1)
  expect(post.mock.calls[0][0]).toMatchObject({ type: "crewship.pages.boot/v1", artifact: { format: "crewship-page-preview/v1" } })
  expect(post.mock.calls[0][2]).toHaveLength(1)
  fireEvent.load(frame)
  expect(post).toHaveBeenCalledTimes(1)
  expect(screen.getByRole("alert").textContent).toContain("navigated away")
  ;(post.mock.calls[0][2] as MessagePort[])[0].close()
})

it.each([
  ["no runtime origin", { ...runtime, runtime_url: "" }, "separate application domain"],
  ["a runtime on the Studio site", { ...runtime, runtime_url: `${window.location.origin}/api/v1/pages/runtime/bootstrap` }, "separate application domain"],
])("refuses %s without rendering a frame", (_, value, message) => {
  render(<ArtifactInteractivePreview {...props} runtime={value} />)
  expect(screen.queryByTitle("Preview of Poll")).toBeNull()
  expect(screen.getByRole("alert").textContent).toContain(message)
})

it("keeps Dashboard filter preferences local to the current reader and closes them for other previews", async () => {
  const aliceKey = viewerPrefsKey("alice", "ws", "pg")
  const bobKey = viewerPrefsKey("bob", "ws", "pg")
  const storage = new Map([[aliceKey, '{"crew":"Alpha"}']])
  const get = vi.spyOn(window.localStorage, "getItem").mockImplementation(key => storage.get(key) ?? null)
  const set = vi.spyOn(window.localStorage, "setItem").mockImplementation((key, value) => { storage.set(key, value) })
  const remove = vi.spyOn(window.localStorage, "removeItem").mockImplementation(key => { storage.delete(key) })
  state.send.mockClear()
  const ports: MessagePort[] = []
  const bind = () => {
    const frame = screen.getByTitle("Preview of Poll") as HTMLIFrameElement
    const post = vi.fn()
    Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
    fireEvent.load(frame)
    const port = (post.mock.calls[0][2] as MessagePort[])[0]
    ports.push(port)
    const replies = new Map<number, unknown>()
    port.onmessage = event => { if (event.data?.type === INTERACTIVE_RESPONSE) replies.set(event.data.id, event.data) }
    return async (id: number, method: string, params: object = {}) => {
      port.postMessage({ type: INTERACTIVE_REQUEST, id, method, params })
      await vi.waitFor(() => expect(replies.has(id)).toBe(true))
      return replies.get(id)
    }
  }
  const view = render(<ArtifactInteractivePreview {...props} canWrite={false} rememberViewerPrefs />)
  try {
    const alice = bind()
    expect(await alice(1, "prefs.get")).toMatchObject({ result: { value: { crew: "Alpha" } } })
    state.user = { id: "bob", name: "Bob" }
    view.rerender(<ArtifactInteractivePreview {...props} canWrite={false} rememberViewerPrefs />)
    const bob = bind()
    expect(await bob(1, "prefs.get")).toMatchObject({ result: { value: null } })
    expect(await bob(2, "prefs.set", { value: { crew: "Beta" } })).toMatchObject({ result: { saved: true } })
    expect(window.localStorage.getItem(aliceKey)).toBe('{"crew":"Alpha"}')
    expect(window.localStorage.getItem(bobKey)).toBe('{"crew":"Beta"}')
    view.rerender(<ArtifactInteractivePreview {...props} canWrite={false} />)
    expect(await bind()(1, "prefs.get")).toMatchObject({ code: "unavailable" })
    expect(state.send).not.toHaveBeenCalled()
  } finally {
    view.unmount()
    ports.forEach(port => port.close())
    get.mockRestore(); set.mockRestore(); remove.mockRestore()
  }
})

it("removes the frame when the session ends", () => {
  render(<ArtifactInteractivePreview {...props} />)
  expect(screen.getByTitle("Preview of Poll")).toBeTruthy()
  act(() => { window.dispatchEvent(new Event("auth:session-expired")) })
  expect(screen.queryByTitle("Preview of Poll")).toBeNull()
})

it("explains the desktop browser requirement on mobile even with a runtime", () => {
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: "Android Chrome/130.0 Mobile" })
  render(<ArtifactInteractivePreview {...props} />)
  expect(screen.getByRole("alert")).toHaveTextContent("desktop Chrome or Edge")
  expect(screen.queryByTitle(props.title)).toBeNull()
})

const framesOf = () => screen.queryAllByTitle("Preview of Poll") as HTMLIFrameElement[]
/** The frame loads and its page says that it is there. */
async function draw(frame: HTMLIFrameElement) {
  const post = vi.fn()
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
  fireEvent.load(frame)
  const port = (post.mock.calls[0][2] as MessagePort[])[0]
  port.postMessage({ type: INTERACTIVE_READY })
  await vi.waitFor(() => expect(frame.style.opacity).toBe("1"))
  return port
}

it("keeps the version in view until the agent's next one has drawn", async () => {
  const view = render(<ArtifactInteractivePreview {...props} />)
  expect(screen.getByRole("status")).toHaveTextContent("Loading interactive artifact…")
  const [first] = framesOf()
  const ports = [await draw(first)]
  view.rerender(<ArtifactInteractivePreview {...props} codeVersion={3} />)
  // The same element, never moved: a frame that moves loads again.
  expect(framesOf()[0]).toBe(first)
  expect(framesOf()).toHaveLength(2)
  expect(first.style.opacity).toBe("1")
  // What is entered now would be gone in a moment.
  expect(first.closest("[inert]")).not.toBeNull()
  expect(screen.queryByText("Loading interactive artifact…")).toBeNull()
  // Yet another version: the one that never drew goes, the one in view stays.
  const third = framesOf()[1]
  view.rerender(<ArtifactInteractivePreview {...props} codeVersion={4} />)
  expect(framesOf()[0]).toBe(first)
  expect(third.isConnected).toBe(false)
  const next = framesOf()[1]
  ports.push(await draw(next))
  expect(framesOf()).toEqual([next])
  expect(next.closest("[inert]")).toBeNull()
  ports.forEach(port => port.close())
})

it.each([["the right to write", { canWrite: false }], ["the screen", { path: "other.html" }]])("does not keep it when %s changed, nor bring it back later", async (_, change) => {
  const all = [...files, { path: "other.html", media_type: "text/html", content: "<p>Other</p><script>1</script>" }]
  const view = render(<ArtifactInteractivePreview {...props} files={all} />)
  const port = await draw(framesOf()[0])
  view.rerender(<ArtifactInteractivePreview {...props} files={all} {...change} codeVersion={3} />)
  expect(framesOf()).toHaveLength(1)
  expect(framesOf()[0].style.opacity).toBe("0")
  view.rerender(<ArtifactInteractivePreview {...props} files={all} codeVersion={3} />)
  expect(framesOf()).toHaveLength(1)
  port.close()
})

it("waits with the next version while the person has something typed, and opens it once that is saved", async () => {
  const view = render(<ArtifactInteractivePreview {...props} latest />)
  const [first] = framesOf()
  const port = await draw(first)
  port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
  await new Promise(done => setTimeout(done, 20))
  view.rerender(<ArtifactInteractivePreview {...props} latest codeVersion={3} />)
  expect(framesOf()).toEqual([first])
  expect(first.closest("[inert]")).toBeNull()
  expect(screen.getByRole("button", { name: "Show" })).toBeVisible()
  // Its data is still read, from the version this person may read.
  state.send.mockClear()
  state.send.mockResolvedValue(Response.json({ collection: "votes", code_version: 3, documents: [] }))
  port.postMessage({ type: INTERACTIVE_REQUEST, id: 1, method: "data.get", params: { collection: "votes" } })
  await vi.waitFor(() => expect(state.send).toHaveBeenCalled())
  expect(state.send.mock.calls[0][0]).toContain("version=3")
  port.postMessage({ type: INTERACTIVE_TYPED, typed: false })
  await vi.waitFor(() => expect(framesOf()).toHaveLength(2))
  expect(screen.queryByRole("button", { name: "Show" })).toBeNull()
  port.close()
})

it("opens the next version at once when the person asks for it", async () => {
  const view = render(<ArtifactInteractivePreview {...props} latest />)
  const port = await draw(framesOf()[0])
  port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
  await new Promise(done => setTimeout(done, 20))
  view.rerender(<ArtifactInteractivePreview {...props} latest codeVersion={3} />)
  expect(screen.getByTestId("agent-working")).toHaveTextContent("New version ready. Showing it clears what you typed.")
  fireEvent.click(screen.getByRole("button", { name: "Show" }))
  expect(framesOf()).toHaveLength(2)
  const next = await draw(framesOf()[1])
  expect(framesOf()).toHaveLength(1)
  port.close(); next.close()
})

/** One mounted preview that goes from App to App, as where pages are switched. */
function switching() {
  const ports: MessagePort[] = []
  const view = render(<ArtifactInteractivePreview {...props} latest />)
  const show = (pageId: string, codeVersion: number, more: object = {}) => view.rerender(<ArtifactInteractivePreview {...props} latest pageId={pageId} codeVersion={codeVersion} {...more} />)
  const type_ = async (port: MessagePort) => {
    port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
    await act(async () => { await new Promise(done => setTimeout(done, 20)) })
  }
  const ready = async (write = false) => {
    const port = await draw(framesOf().at(-1)!)
    ports.push(port)
    if (write) await type_(port)
    return port
  }
  return { show, ready, write: type_, offer: () => screen.queryByRole("button", { name: "Show" }), end: () => ports.forEach(port => port.close()) }
}

it("does not make another App wait for what is typed in this one", async () => {
  const { show, ready, offer, end } = switching()
  await ready(true)
  show("pg", 3)
  expect(offer()).not.toBeNull()
  show("other", 2)
  await ready()
  show("other", 3)
  expect(offer()).toBeNull()
  expect(framesOf()).toHaveLength(2)
  end()
})

it("lets another App wait although this one's next version was asked for", async () => {
  const { show, ready, offer, end } = switching()
  await ready(true)
  show("pg", 3)
  fireEvent.click(offer()!)
  show("other", 2)
  await ready(true)
  show("other", 3)
  expect(offer()).not.toBeNull()
  expect(framesOf()).toHaveLength(1)
  end()
})

it.each(["another App", "an older version"])("starts anew in a version that is opened again after %s", async away => {
  const { show, ready, write, offer, end } = switching()
  await ready(true)
  if (away === "another App") show("other", 2)
  else show("pg", 1, { latest: false })
  await ready()
  show("pg", 2)
  const port = await ready()
  show("pg", 3)
  expect(offer()).toBeNull()
  // What is typed in it now is waited for again.
  show("pg", 2)
  await write(port)
  show("pg", 3)
  expect(offer()).not.toBeNull()
  end()
})

it("tells a page that waits nothing about collections only the next version has", async () => {
  const view = render(<ArtifactInteractivePreview {...props} latest />)
  const port = await draw(framesOf()[0])
  port.postMessage({ type: INTERACTIVE_TYPED, typed: true })
  await new Promise(done => setTimeout(done, 20))
  view.rerender(<ArtifactInteractivePreview {...props} latest codeVersion={3} runtime={{ ...runtime, collections: ["votes", "salaries"] }} />)
  state.send.mockResolvedValue(Response.json({ collections: [{ name: "votes", documents: 2 }, { name: "salaries", documents: 9 }] }))
  const said = new Promise<unknown>(done => { port.onmessage = event => done(event.data) })
  port.postMessage({ type: INTERACTIVE_REQUEST, id: 1, method: "data.list", params: {} })
  expect(await said).toMatchObject({ result: { collections: [{ name: "votes", documents: 2 }] } })
  expect(JSON.stringify(await said)).not.toContain("salaries")
  port.close()
})
