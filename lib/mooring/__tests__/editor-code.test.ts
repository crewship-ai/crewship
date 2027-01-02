import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { isEditorCodePath, prepareEditorCode, serveEditorCode } from "../editor-code"

const bundle = `/_editor/b/${"a".repeat(64)}/`
const fetched = vi.fn()

beforeEach(() => { fetched.mockReset(); fetched.mockImplementation(async () => new Response("code")); vi.stubGlobal("fetch", fetched) })
afterEach(() => { vi.unstubAllGlobals() })

/** A frame whose document asks like internal/editororigin/codecache.js. */
function open(src: string, from?: object, onArrival?: (arriving: boolean) => void) {
  // This DOM loads no frames; only the window's identity matters here.
  const frame = { contentWindow: {} } as HTMLIFrameElement
  serveEditorCode(frame, src, onArrival)
  const { port1, port2 } = new MessageChannel()
  const answers: unknown[] = []
  port1.onmessage = event => { answers.push(event.data) }
  window.dispatchEvent(Object.assign(new Event("message"), { source: frame.contentWindow, origin: "null", data: { type: "crewship:editor-code", protocol: 1 }, ports: [port2], ...from }))
  return { ask: (name: unknown) => port1.postMessage(name), answers }
}

const settle = () => new Promise(resolve => setTimeout(resolve, 30))

describe("serveEditorCode", () => {
  it("fetches the bundle's own file without cookies", async () => {
    const { ask, answers } = open(bundle + "index.html?host=port")
    ask("app_bg.wasm")
    await vi.waitFor(() => expect(answers).toHaveLength(2))
    expect(answers[0]).toBe("coming")
    expect(fetched).toHaveBeenCalledExactlyOnceWith(bundle + "app_bg.wasm", { credentials: "omit", cache: "force-cache" })
  })

  it.each(["../../../api/v1/secret", "/api/v1/x.wasm", "app.js", "a/../b.wasm", "x.wasm?y", "https://other.test/a.wasm", 7])("fetches nothing for %s", async name => {
    const { ask, answers } = open(bundle + "index.html")
    ask(name)
    await vi.waitFor(() => expect(answers).toEqual([null]))
    expect(fetched).not.toHaveBeenCalled()
  })

  it("says while the code is on its way and once it is through", async () => {
    let line!: ReadableStreamDefaultController<Uint8Array>
    fetched.mockResolvedValue(new Response(new ReadableStream<Uint8Array>({ start(controller) { line = controller } })))
    const arrival = vi.fn()
    const { ask, answers } = open(bundle + "index.html", undefined, arrival)
    ask("app_bg.wasm")
    await vi.waitFor(() => expect(answers).toHaveLength(2))
    const text = new Response(answers[1] as ReadableStream).text()
    line.enqueue(new TextEncoder().encode("co"))
    await settle()
    expect(arrival.mock.calls).toEqual([[true]])
    line.enqueue(new TextEncoder().encode("de"))
    line.close()
    expect(await text).toBe("code")
    expect(arrival.mock.calls).toEqual([[true], [false]])
  })

  it("says the wait is over when the page cannot get the code", async () => {
    fetched.mockResolvedValue(new Response("no", { status: 403 }))
    const arrival = vi.fn()
    open(bundle + "index.html", undefined, arrival).ask("app_bg.wasm")
    await vi.waitFor(() => expect(arrival.mock.calls).toEqual([[true], [false]]))
  })

  it("tells the frame to download the file itself when the page cannot", async () => {
    fetched.mockResolvedValue(new Response("no", { status: 403 }))
    const { ask, answers } = open(bundle + "index.html")
    ask("app_bg.wasm")
    await vi.waitFor(() => expect(answers).toEqual(["coming", null]))
  })

  it.each<[string, string, object]>([
    ["another window", bundle + "index.html", { source: window }],
    ["another origin", bundle + "index.html", { origin: "https://other.test" }],
    ["an editor on its own host", "https://editor.test/b/" + "a".repeat(64) + "/index.html", {}],
  ])("does not answer %s", async (_, src, from) => {
    const { ask, answers } = open(src, from)
    ask("app_bg.wasm")
    await settle()
    expect(answers).toEqual([])
    expect(fetched).not.toHaveBeenCalled()
  })
})

describe("prepareEditorCode", () => {
  it("downloads one after another, each once, and stops between files", async () => {
    const paths = ["one", "two", "three"].map(name => `${bundle}${name}.wasm`)
    let finish = () => {}
    fetched.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(new Response("code")) }))
    const stop = prepareEditorCode(paths)
    await settle()
    expect(fetched).toHaveBeenCalledTimes(1)
    stop()
    finish()
    await settle()
    expect(fetched).toHaveBeenCalledTimes(1)
    prepareEditorCode(paths)
    await vi.waitFor(() => expect(fetched).toHaveBeenCalledTimes(3))
    expect(fetched.mock.calls.map(call => call[0])).toEqual(paths)
  })

  it("ends the download of an editor that is no longer wanted", async () => {
    const [other, wanted] = ["other", "wanted"].map(name => `${bundle}${name}.wasm`)
    let signal: AbortSignal | undefined
    fetched.mockImplementationOnce((_path: string, init: RequestInit) => new Promise((_, reject) => { signal = init.signal ?? undefined; signal?.addEventListener("abort", () => reject(new Error("aborted"))) }))
    // The list goes on without being stopped: the newer call alone decides what comes next.
    prepareEditorCode([other, `${bundle}third.wasm`, wanted])
    await settle()
    prepareEditorCode([wanted])
    await settle()
    expect(signal?.aborted).toBe(true)
    expect(fetched.mock.calls.map(call => call[0])).toEqual([other, wanted])
    // Wanted again later: it starts anew.
    prepareEditorCode([other])
    await settle()
    expect(fetched.mock.calls.map(call => call[0])).toEqual([other, wanted, other])
  })

  it("tries again after a refusal", async () => {
    fetched.mockResolvedValueOnce(new Response("no", { status: 503 }))
    const path = `${bundle}again.wasm`
    prepareEditorCode([path])
    await settle()
    prepareEditorCode([path])
    await settle()
    expect(fetched).toHaveBeenCalledTimes(2)
  })
})

it("accepts only paths of an editor on this origin", () => {
  expect(isEditorCodePath(bundle + "app_bg.wasm")).toBe(true)
  for (const path of ["https://other.test" + bundle + "app.wasm", "/api/v1/a.wasm", bundle + "app.js", bundle + "../a.wasm", undefined]) expect(isEditorCodePath(path)).toBe(false)
})
