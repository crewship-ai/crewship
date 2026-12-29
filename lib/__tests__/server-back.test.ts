import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { observeServer, SERVER_BACK_GAP_MS, SERVER_BACK_SPREAD_MS, serverReconnected, watchServerBack } from "../server-back"

const OWN = "X-Crewship-Server-Version"
let clock = Date.UTC(2026, 0, 1), lastOwn = ""
const date = () => new Date(clock).toUTCString()
/** The server itself: its header and a new Date. */
const answer = (status = 200) => { clock += 1_000; lastOwn = date(); return observeServer(async () => new Response(null, { status, headers: { [OWN]: "1.0", Date: date() } })) }
/** The last answer once more, from the browser's cache. */
const cached = () => observeServer(async () => new Response(null, { headers: { [OWN]: "1.0", Date: lastOwn } }))
/** Something in front of the server. */
const proxy = (status = 200) => { clock += 1_000; return observeServer(async () => new Response("<html>", { status, headers: { Date: date() } })) }
const fail = () => observeServer(async () => { throw new TypeError("Failed to fetch") }).catch(() => {})
const answer503 = () => proxy(503)
let stops: Array<() => void> = []
const watch = (options: Parameters<typeof watchServerBack>[0]) => { const stop = watchServerBack(options); stops.push(stop); return stop }

beforeEach(async () => { vi.useFakeTimers(); await answer() })
afterEach(() => { for (const stop of stops) stop(); stops = []; vi.restoreAllMocks(); vi.useRealTimers() })

describe("the server is back", () => {
  it.each([["no connection", fail], ["502", () => answer(502)], ["503", () => answer(503)], ["504", () => answer(504)]])("is heard at the first answer after %s, once", async (_, down) => {
    const ask = vi.fn()
    watch({ waiting: () => true, ask })
    await answer(); await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).not.toHaveBeenCalled()
    await down(); await answer(); await answer()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("is heard when a dropped live connection opens again", async () => {
    const ask = vi.fn()
    watch({ waiting: () => true, ask })
    serverReconnected(); await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("is not heard from an answer to a request sent before the failure, nor from a request the page gave up", async () => {
    const ask = vi.fn()
    watch({ waiting: () => true, ask })
    let late!: (response: Response) => void
    const older = observeServer(() => new Promise(resolve => { late = resolve }))
    await vi.advanceTimersByTimeAsync(100); await fail(); late(new Response(null, { headers: { [OWN]: "1.0" } })); await older
    await vi.advanceTimersByTimeAsync(5_000)
    expect(ask).not.toHaveBeenCalled()
    await answer(); await vi.advanceTimersByTimeAsync(5_000)
    expect(ask).toHaveBeenCalledTimes(1)
    const gone = new AbortController(); gone.abort()
    await observeServer(async () => { throw gone.signal.reason }, gone.signal).catch(() => {})
    await answer(); await vi.advanceTimersByTimeAsync(60_000)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("is heard after a request that got no answer for a long time and was given up", async () => {
    const ask = vi.fn(), limit = new AbortController()
    watch({ waiting: () => true, ask })
    const stalled = observeServer(() => new Promise((_, reject) => limit.signal.addEventListener("abort", () => reject(limit.signal.reason))), limit.signal).catch(() => {})
    await vi.advanceTimersByTimeAsync(30_000); limit.abort(); await stalled
    await answer(); await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("lets 20 documents ask once each, spread over the time and not at one moment", async () => {
    let next = 0
    vi.spyOn(Math, "random").mockImplementation(() => (next++ % 20) / 20)
    const asked: number[] = [], from = Date.now()
    for (let i = 0; i < 20; i++) { let open = true; watch({ waiting: () => open, ask: () => { open = false; asked.push(Date.now() - from) } }) }
    await fail(); await answer(); serverReconnected()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(asked).toHaveLength(20)
    expect(Math.max(...asked)).toBeLessThanOrEqual(SERVER_BACK_SPREAD_MS)
    for (let at = 0; at < SERVER_BACK_SPREAD_MS; at += 200) expect(asked.filter(time => time >= at && time < at + 200).length).toBeLessThanOrEqual(2)
  })
  it.each([[undefined, [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11]], [60_000, [0, 1, 3, 7]]])("keeps its distance while the server keeps failing and answering (limit %s)", async (maxGapMs, expected) => {
    vi.spyOn(Math, "random").mockReturnValue(0)
    const asked: number[] = [], from = Date.now()
    watch({ waiting: () => true, maxGapMs, ask: () => asked.push(Date.now() - from) })
    for (let second = 0; second < 59; second++) { await fail(); await answer(); await vi.advanceTimersByTimeAsync(1_000) }
    expect(asked).toEqual(expected.map(times => times * SERVER_BACK_GAP_MS))
  })
  it.each([["a proxy's page", () => proxy()], ["a proxy's error", () => proxy(404)], ["a cached answer", cached]])("is not taken from %s between the failures, and the real return is still asked about at once", async (_, other) => {
    const ask = vi.fn()
    watch({ waiting: () => true, ask, maxGapMs: 60_000 })
    for (let i = 0; i < 20; i++) { await answer503(); await vi.advanceTimersByTimeAsync(1_000); await other(); await vi.advanceTimersByTimeAsync(1_000) }
    expect(ask).not.toHaveBeenCalled()
    await answer(); await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("is asked about at once although an earlier return came to nothing", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0.5)
    const ask = vi.fn()
    watch({ waiting: () => true, ask })
    await fail(); await answer(); await vi.advanceTimersByTimeAsync(1_000)
    expect(ask).toHaveBeenCalledTimes(1)
    // A second one so soon waits for its turn; the return after a real silence does not.
    await fail(); await answer(); await fail(); await vi.advanceTimersByTimeAsync(2_600)
    expect(ask).toHaveBeenCalledTimes(1)
    await answer(); await vi.advanceTimersByTimeAsync(1_000)
    expect(ask).toHaveBeenCalledTimes(2)
  })
  it("is heard from any answer while the server's header has never been seen", async () => {
    vi.resetModules()
    const own = await import("../server-back"), ask = vi.fn()
    stops.push(own.watchServerBack({ waiting: () => true, ask }))
    await own.observeServer(async () => new Response(null, { status: 503 })); await own.observeServer(async () => new Response())
    await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).toHaveBeenCalledTimes(1)
  })
  it("passes the answer on although its headers cannot be read", async () => {
    const given = new Response("saved")
    vi.spyOn(given.headers, "get").mockImplementation(() => { throw new TypeError("no headers") })
    vi.spyOn(given.headers, "has").mockImplementation(() => { throw new TypeError("no headers") })
    await expect(observeServer(async () => given)).resolves.toBe(given)
  })
  it("asks nothing when nothing waits, after it was stopped, or in a hidden tab until it is shown", async () => {
    const idle = vi.fn(), ended = vi.fn(), ask = vi.fn()
    watch({ waiting: () => false, ask: idle }); watch({ waiting: () => true, ask: ended })()
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden")
    watch({ waiting: () => true, ask })
    await fail(); await answer(); await vi.advanceTimersByTimeAsync(60_000)
    expect(ask).not.toHaveBeenCalled()
    visibility.mockReturnValue("visible"); document.dispatchEvent(new Event("visibilitychange"))
    await vi.advanceTimersByTimeAsync(SERVER_BACK_SPREAD_MS)
    expect(ask).toHaveBeenCalledTimes(1); expect(idle).not.toHaveBeenCalled(); expect(ended).not.toHaveBeenCalled()
  })
})
