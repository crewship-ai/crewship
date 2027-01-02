import { SessionChangedError } from "@/lib/workspace-availability"
import { act, renderHook } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const { request } = vi.hoisted(() => ({ request: vi.fn() }))
vi.mock("@/hooks/use-websocket", () => ({ useWebSocket: () => ({ status: "connected", send: vi.fn(), disconnect: vi.fn(), reconnect: vi.fn() }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request, AUTH_EVENT: "auth:session-expired" }))
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useChat } from "@/hooks/use-chat"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const KEY = composerDraftKey("me", "private")
const box = () => useComposerStore.getState().drafts[KEY] ?? ""
const saved = (...texts: string[]) => ({
  ok: true, status: 200, headers: new Headers(),
  json: async () => ({ messages: texts.map((content, i) => ({ id: `m${i}`, role: "user", content, ts: "2026-12-26T00:00:00Z" })) }),
})

/** The run request answers with `run`, every history read with the next of `reads` (the last one repeats). */
function server(run: () => Promise<unknown>, ...reads: (() => Promise<unknown>)[]) {
  let read = 0
  request.mockImplementation((url: string) => url.includes("/restricted-run?") ? run() : url.includes("/messages") ? reads[Math.min(read++, reads.length - 1)]() : Promise.resolve({ ok: false, status: 404 }))
}
const offline = () => Promise.reject(new TypeError("Failed to fetch"))

function open() {
  return renderHook(({ sessionId }) => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId, workspaceId: "workspace", currentUserId: "me", executionProfile: "restricted" }), { initialProps: { sessionId: "private" } })
}
const says = (result: ReturnType<typeof open>["result"], text: string) => result.current.turns.filter((t) => t.role === "user" && t.parts.some((p) => p.content === text)).length
/** In steps: effects started by one step (the next look at the history) run before the following one. */
const wait = async (ms: number) => { for (let left = ms; left >= 0; left -= 5000) await act(async () => { await vi.advanceTimersByTimeAsync(Math.min(left, 5000)) }) }

beforeEach(() => {
  vi.useFakeTimers()
  vi.clearAllMocks()
  useComposerStore.setState({ drafts: {} })
})
afterEach(() => vi.useRealTimers())

const unconfirmed = (result: ReturnType<typeof open>["result"]) => result.current.turns.filter((t) => t.unconfirmed)
const runs = () => request.mock.calls.filter(([url]) => String(url).includes("/restricted-run?")).length
const message = (id: string, content: string) => ({ id, role: "user" as const, content, timestamp: new Date("2026-12-26T00:00:00Z") })

describe("a restricted send that got no answer", () => {
  it("stays on screen as not confirmed, out of the box, and is never sent again by itself", async () => {
    server(offline, offline, async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("please check the invoice") })
    await wait(300_000)
    expect(box()).toBe("")
    expect(unconfirmed(result)).toHaveLength(1)
    expect(says(result, "please check the invoice")).toBe(1)
    expect(runs()).toBe(1)
  })

  it("goes back in the box only when the person takes it back", async () => {
    server(offline, async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("please check the invoice") })
    await wait(0)
    act(() => useComposerStore.getState().setDraft(KEY, "and hello"))
    const id = unconfirmed(result)[0].id
    act(() => { result.current.takeBackUnconfirmed(id); result.current.takeBackUnconfirmed(id) })
    expect(box()).toBe("and hello\n\nplease check the invoice")
    expect(says(result, "please check the invoice")).toBe(0)
    await wait(60_000)
    expect(runs()).toBe(1)
  })

  it.each([["no connection", offline], ["a gateway error", () => Promise.resolve({ ok: false, status: 504 })]])("after %s it does not claim a refusal, and the error leaves with the message", async (_what, run) => {
    server(run, async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("please check the invoice") })
    await wait(0)
    expect(result.current.turns.flatMap((t) => t.parts).filter((p) => p.type === "error").map((p) => p.content)).toEqual(["The server did not answer."])
    act(() => { result.current.takeBackUnconfirmed(unconfirmed(result)[0].id) })
    expect(result.current.turns).toEqual([])
  })

  it("taken back, it takes no error about another message with it", async () => {
    let run: () => Promise<unknown> = offline
    server(() => run(), async () => saved())
    const { result } = open()
    const errors = () => result.current.turns.flatMap((t) => t.parts).filter((p) => p.type === "error").map((p) => p.content)
    act(() => { result.current.sendMessage("the lost one") })
    await wait(0)
    const lost = unconfirmed(result)[0].id
    act(() => result.current.loadHistory([]))
    expect(errors()).toEqual([])
    run = () => Promise.resolve({ ok: false, status: 409 })
    act(() => { result.current.sendMessage("the refused one") })
    await wait(0)
    expect(errors()).toHaveLength(1)
    const about = errors()
    act(() => { result.current.takeBackUnconfirmed(lost) })
    expect(errors()).toEqual(about)
    expect(says(result, "the lost one")).toBe(0)
  })

  it("does not send it again with Answer again", async () => {
    server(offline, async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("please check the invoice") })
    await wait(0)
    act(() => { result.current.regenerateLastTurn() })
    await wait(0)
    expect(runs()).toBe(1)
  })

  it.each([["at the first look", 0], ["much later", 6]])("becomes an ordinary message when the server had saved it, seen %s", async (_when, misses) => {
    server(offline, ...Array.from({ length: misses }, () => async () => saved()), async () => saved("please check the invoice"))
    const { result } = open()
    act(() => { result.current.sendMessage("please check the invoice") })
    await wait(300_000)
    expect(unconfirmed(result)).toHaveLength(0)
    expect(says(result, "please check the invoice")).toBe(1)
    expect(box()).toBe("")
  })

  it("does not take an earlier identical message for this one", async () => {
    server(offline, async () => saved("yes"))
    const { result } = open()
    act(() => { result.current.loadHistory([message("m0", "yes")]) })
    act(() => { result.current.sendMessage("yes") })
    await wait(20_000)
    expect(unconfirmed(result)).toHaveLength(1)
    expect(says(result, "yes")).toBe(2)
  })

  it("outlives a history reload, and gives way to the saved message once it is there", async () => {
    server(offline, offline)
    const { result } = open()
    act(() => { result.current.sendMessage("question") })
    await wait(0)
    act(() => { result.current.loadHistory([message("m0", "earlier")]) })
    expect(unconfirmed(result)).toHaveLength(1)
    act(() => { result.current.loadHistory([message("m0", "earlier"), message("m1", "question")]) })
    expect(unconfirmed(result)).toHaveLength(0)
    expect(says(result, "question")).toBe(1)
  })

  it("is there again after another chat was opened meanwhile, and not in that chat", async () => {
    let lose: (e: Error) => void = () => {}
    server(() => new Promise((_, reject) => { lose = reject }), offline)
    const { result, rerender } = open()
    act(() => { result.current.sendMessage("question") })
    rerender({ sessionId: "other" })
    lose(new TypeError("Failed to fetch"))
    await wait(0)
    act(() => { result.current.loadHistory([]) })
    expect(says(result, "question")).toBe(0)
    rerender({ sessionId: "private" })
    act(() => { result.current.loadHistory([]) })
    expect(unconfirmed(result)).toHaveLength(1)
  })

  it("is kept when Stop was pressed before the answer", async () => {
    let lose: (e: Error) => void = () => {}
    server(() => new Promise((_, reject) => { lose = reject }), offline)
    const { result } = open()
    act(() => { result.current.sendMessage("question") })
    act(() => { result.current.stopGeneration() })
    lose(new DOMException("Aborted", "AbortError"))
    await wait(0)
    expect(unconfirmed(result)).toHaveLength(1)
    expect(box()).toBe("")
  })

  it("goes back in the box when the server refused it, because the agent still answers the previous one", async () => {
    server(async () => ({ ok: false, status: 409 }), async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("one more thing") })
    await wait(0)
    expect(box()).toBe("one more thing")
    expect(says(result, "one more thing")).toBe(0)
  })

  it("goes back in the box when another sign-in began in this browser", async () => {
    server(async () => { throw new SessionChangedError() }, async () => saved())
    const { result } = open()
    act(() => { result.current.sendMessage("one more thing") })
    await wait(0)
    expect(box()).toBe("one more thing")
    expect(says(result, "one more thing")).toBe(0)
    expect(unconfirmed(result)).toHaveLength(0)
  })

  it("is an ordinary message when only the reply was cut off", async () => {
    server(async () => ({ ok: true, status: 200, body: { getReader: () => ({ read: offline }) } }), async () => saved("question"))
    const { result } = open()
    act(() => { result.current.sendMessage("question") })
    await wait(20_000)
    expect(box()).toBe("")
    expect(unconfirmed(result)).toHaveLength(0)
    expect(says(result, "question")).toBe(1)
  })
})
