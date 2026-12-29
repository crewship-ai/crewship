import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { renderHook, act } from "@testing-library/react"

// New test file (not an edit to use-websocket.test.ts / .cov.test.ts, which
// are left untouched per repo convention) covering the WS message-size
// guard work: send() must report success/failure instead of silently
// no-oping, and the byte-accounting helper must be correct for the
// large-paste scenario the guard exists for.
//
// Mirrors the MockWebSocket used by the existing use-websocket test files.
let mockInstances: MockWebSocket[] = []

class MockWebSocket {
  url: string
  readyState = 0
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onerror: (() => void) | null = null
  onclose: ((event: { code: number; reason: string }) => void) | null = null
  sent: string[] = []

  static CONNECTING = 0
  static OPEN = 1
  static CLOSING = 2
  static CLOSED = 3

  constructor(url: string) {
    this.url = url
    mockInstances.push(this)
  }

  send(data: string) {
    this.sent.push(data)
  }

  close(code = 1000, reason = "") {
    this.readyState = MockWebSocket.CLOSED
    this.onclose?.({ code, reason })
  }

  receive(type: string) {
    this.onmessage?.({ data: JSON.stringify({ type }) })
  }

  simulateOpen() {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.()
  }
}

import { AUTH_ANSWER_MS, useWebSocket, encodedByteLength, WS_MAX_OUTBOUND_FRAME_BYTES } from "@/hooks/use-websocket"

const tokenFn = (token: string | null) => () => Promise.resolve(token)

describe("useWebSocket send() result", () => {
  beforeEach(() => {
    mockInstances = []
    vi.useFakeTimers()
    vi.stubGlobal("WebSocket", MockWebSocket)
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.stubGlobal("WebSocket", undefined)
  })

  it("waits for a fresh socket carrying the same original credential", async () => {
    const fresh = { token: "new", originalCredential: { binding: "original", expiresAt: Date.now() + 900_000 } }
    const getToken = vi.fn().mockResolvedValueOnce({
      token: "old", originalCredential: { binding: "original", expiresAt: Date.now() + 30_000 },
    }).mockResolvedValueOnce(fresh)
    const { result } = renderHook(() => useWebSocket({ url: "ws://localhost:8080/ws", getToken }))
    await act(async () => {})
    act(() => { mockInstances[0].simulateOpen() })
    const refresh = vi.fn(async () => true)
    let renewal: boolean | Promise<boolean> = false
    await act(async () => { renewal = result.current.ensureCredentialWindow(300_000, refresh) })
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(mockInstances[0].readyState).toBe(MockWebSocket.CLOSED)
    expect(result.current.send({ type: "send_message" })).toBe(false)
    act(() => { mockInstances[1].simulateOpen() })
    expect(result.current.send({ type: "send_message" })).toBe(false)
    expect(mockInstances[1].sent[1]).toBe(JSON.stringify({ type: "ping" }))
    // The Go hub marshals its heartbeat as a ServerMessage with a null payload.
    act(() => { mockInstances[1].onmessage?.({ data: '{"type":"pong","payload":null}' }) })
    expect(result.current.status).toBe("connected")
    expect(await renewal).toBe(true)
    expect(mockInstances[1].sent[0]).toBe(JSON.stringify({ type: "auth", token: "new" }))
    expect(result.current.ensureCredentialWindow(300_000, refresh)).toBe(true)
    expect(refresh).toHaveBeenCalledTimes(1)
  })

  it.each(["opens but never answers", "never opens"])("gives up a renewed connection that %s and reconnects", async (how) => {
    const ticket = (token: string, ms: number) => ({ token, originalCredential: { binding: "original", expiresAt: Date.now() + ms } })
    const getToken = vi.fn().mockResolvedValueOnce(ticket("old", 30_000)).mockResolvedValue(ticket("new", 900_000))
    const { result } = renderHook(() => useWebSocket({ url: "ws://localhost:8080/ws", getToken }))
    await act(async () => {})
    act(() => { mockInstances[0].simulateOpen() })
    let renewal: boolean | Promise<boolean> = false
    await act(async () => { renewal = result.current.ensureCredentialWindow(300_000, async () => true) })
    const dead = mockInstances[1]
    // A dead connection: the browser reports no close for a long time.
    dead.close = () => { dead.readyState = MockWebSocket.CLOSING }
    if (how === "opens but never answers") act(() => { dead.simulateOpen() })
    await act(async () => { await vi.advanceTimersByTimeAsync(AUTH_ANSWER_MS - 1) })
    expect(dead.readyState).not.toBe(MockWebSocket.CLOSING)
    await act(async () => { await vi.advanceTimersByTimeAsync(1) })
    expect(dead.readyState).toBe(MockWebSocket.CLOSING)
    expect(await renewal).toBe(false)
    expect(result.current.status).toBe("connecting")
    // Now an ordinary wait, so Retry works.
    await act(async () => { result.current.retry() })
    expect(mockInstances).toHaveLength(3)
    act(() => { mockInstances[2].simulateOpen() })
    expect(result.current.status).toBe("connected")
    // What the given up one still says changes nothing.
    act(() => { dead.receive("pong"); dead.onclose?.({ code: 1006, reason: "" }) })
    expect(result.current.status).toBe("connected")
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
    expect(mockInstances).toHaveLength(3)
  })

  it("keeps a renewed connection that answered in time", async () => {
    const ticket = (token: string, ms: number) => ({ token, originalCredential: { binding: "original", expiresAt: Date.now() + ms } })
    const getToken = vi.fn().mockResolvedValueOnce(ticket("old", 30_000)).mockResolvedValue(ticket("new", 900_000))
    const { result } = renderHook(() => useWebSocket({ url: "ws://localhost:8080/ws", getToken }))
    await act(async () => {})
    act(() => { mockInstances[0].simulateOpen() })
    await act(async () => { void result.current.ensureCredentialWindow(300_000, async () => true) })
    act(() => { mockInstances[1].simulateOpen(); mockInstances[1].receive("pong") })
    await act(async () => { await vi.advanceTimersByTimeAsync(AUTH_ANSWER_MS * 3) })
    expect(result.current.status).toBe("connected")
    expect(mockInstances).toHaveLength(2)
  })

  it("does not send if the refreshed session is revoked before the authenticated pong", async () => {
    const getToken = vi.fn().mockResolvedValueOnce({
      token: "old", originalCredential: { binding: "original", expiresAt: Date.now() + 30_000 },
    }).mockResolvedValueOnce({
      token: "new", originalCredential: { binding: "original", expiresAt: Date.now() + 900_000 },
    })
    const { result } = renderHook(() => useWebSocket({ url: "ws://localhost:8080/ws", getToken }))
    await act(async () => {})
    act(() => { mockInstances[0].simulateOpen() })
    let renewal: boolean | Promise<boolean> = false
    await act(async () => { renewal = result.current.ensureCredentialWindow(300_000, async () => true) })
    act(() => { mockInstances[1].simulateOpen() })
    expect(result.current.send({ type: "send_message" })).toBe(false)
    act(() => { mockInstances[1].receive("session_revoked") })
    expect(await renewal).toBe(false)
    expect(mockInstances[1].sent.map(data => JSON.parse(data).type)).toEqual(["auth", "ping"])
  })

  it("keeps the send blocked when the refresh belongs to a different login", async () => {
    const getToken = vi.fn().mockResolvedValueOnce({
      token: "old", originalCredential: { binding: "original", expiresAt: Date.now() + 30_000 },
    }).mockResolvedValueOnce({
      token: "different", originalCredential: { binding: "another-login", expiresAt: Date.now() + 900_000 },
    })
    const { result } = renderHook(() => useWebSocket({ url: "ws://localhost:8080/ws", getToken }))
    await act(async () => {})
    act(() => { mockInstances[0].simulateOpen() })
    let allowed: boolean | undefined
    await act(async () => { allowed = await result.current.ensureCredentialWindow(300_000, async () => true) })
    expect(allowed).toBe(false)
    expect(mockInstances).toHaveLength(1)
  })

  it("returns false and does not touch the socket when not OPEN", async () => {
    const { result } = renderHook(() =>
      useWebSocket({ url: "ws://localhost:8080/ws", getToken: tokenFn("t") }),
    )
    await act(async () => { await vi.runAllTimersAsync() })

    let ok: boolean | undefined
    act(() => { ok = result.current.send({ type: "ping" }) })

    expect(ok).toBe(false)
    expect(mockInstances[0].sent).toHaveLength(0)
  })

  it("returns true and forwards the frame once the socket is OPEN", async () => {
    const { result } = renderHook(() =>
      useWebSocket({ url: "ws://localhost:8080/ws", getToken: tokenFn("t") }),
    )
    await act(async () => { await vi.runAllTimersAsync() })
    act(() => { mockInstances[0].simulateOpen() })

    let ok: boolean | undefined
    act(() => { ok = result.current.send({ type: "ping" }) })

    expect(ok).toBe(true)
    // simulateOpen sends the post-open auth frame first, then the ping.
    expect(mockInstances[0].sent).toHaveLength(2)
    expect(mockInstances[0].sent[1]).toBe(JSON.stringify({ type: "ping" }))
  })

  it("returns false again after the socket drops back to non-OPEN", async () => {
    const { result } = renderHook(() =>
      useWebSocket({ url: "ws://localhost:8080/ws", getToken: tokenFn("t") }),
    )
    await act(async () => { await vi.runAllTimersAsync() })
    act(() => { mockInstances[0].simulateOpen() })
    act(() => { mockInstances[0].close(1006, "abnormal") })

    let ok: boolean | undefined
    act(() => { ok = result.current.send({ type: "ping" }) })
    expect(ok).toBe(false)
  })
})

describe("encodedByteLength", () => {
  it("matches JS string length for plain ASCII", () => {
    expect(encodedByteLength("hello world")).toBe(11)
  })

  it("counts multi-byte UTF-8 characters correctly, not UTF-16 code units", () => {
    // A single emoji is a surrogate pair in JS (length 2) but 4 bytes on
    // the wire in UTF-8. This is exactly the miscount a naive
    // `.length`-based guard would get wrong.
    const emoji = "🚀"
    expect(emoji.length).toBe(2)
    expect(encodedByteLength(emoji)).toBe(4)
  })

  it("sizes a large multi-byte paste far above its JS .length", () => {
    const bigEmojiPaste = "🚀".repeat(20000) // 40,000 UTF-16 units, 80,000 bytes
    expect(encodedByteLength(bigEmojiPaste)).toBeGreaterThan(WS_MAX_OUTBOUND_FRAME_BYTES)
    expect(bigEmojiPaste.length).toBeLessThan(WS_MAX_OUTBOUND_FRAME_BYTES)
  })
})
