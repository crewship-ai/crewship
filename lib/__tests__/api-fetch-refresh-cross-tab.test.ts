import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"

// Tabs of one browser share the refresh cookie. A refresh rotates it, and the
// server treats a second use of a rotated token outside its short reuse grace
// as theft and revokes the session (nextauth.go RefreshToken). api-fetch
// shares one refresh across tabs: under Web Locks a tab that waited for
// another tab's refresh does not rotate again, and without Web Locks a tab
// that heard another tab start waits for its result.
//
// The model is the server and the shared jar: a refresh presents whatever
// token the jar holds when it is SENT, and the jar learns the successor only
// when the response ARRIVES. Each "tab" is a fresh instance of the module; the
// fake BroadcastChannel delivers asynchronously to every other instance, as a
// real one does.

type Api = typeof import("../api-fetch")

const server = { current: "t0", jar: "t0", revoked: false, sent: [] as string[], delayMs: 50, rotations: 0, unavailable: 0 }

function respond(status: number, body: unknown): Response {
  const text = JSON.stringify(body)
  return { ok: status === 200, status, json: () => Promise.resolve(JSON.parse(text)), text: () => Promise.resolve(text), clone() { return this } } as unknown as Response
}

const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
  expect(init?.credentials).toBe("include")
  const presented = server.jar
  server.sent.push(presented)
  return new Promise<Response>((resolve) => setTimeout(() => {
    if (server.unavailable > 0) {
      server.unavailable--
      return resolve(respond(503, { error: "unavailable" }))
    }
    if (server.revoked) return resolve(respond(401, { error: "session_revoked" }))
    if (presented !== server.current) {
      server.revoked = true
      return resolve(respond(401, { error: "session_revoked" }))
    }
    server.current = `t${++server.rotations}`
    server.jar = server.current
    resolve(respond(200, { ok: true }))
  }, server.delayMs))
})

class FakeBroadcastChannel {
  static open: FakeBroadcastChannel[] = []
  name: string
  onmessage: ((ev: MessageEvent) => void) | null = null
  closed = false
  constructor(name: string) {
    this.name = name
    FakeBroadcastChannel.open.push(this)
  }
  postMessage(data: unknown) {
    for (const peer of FakeBroadcastChannel.open) {
      if (peer === this || peer.closed || peer.name !== this.name) continue
      void Promise.resolve().then(() => peer.onmessage?.({ data } as MessageEvent))
    }
  }
  close() {
    this.closed = true
  }
}

/** In-memory exclusive Web Locks: FIFO per name, `signal` cancels a waiter. */
function fakeLocks() {
  let tail: Promise<void> = Promise.resolve()
  return {
    request<T>(_name: string, options: { signal?: AbortSignal }, run: () => Promise<T>): Promise<T> {
      const previous = tail
      let release!: () => void
      tail = new Promise<void>((resolve) => { release = resolve })
      const aborted = new Promise<never>((_, reject) => options.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError"))))
      return Promise.race([previous.then(() => "granted" as const), aborted]).then(
        async () => {
          try { return await run() } finally { release() }
        },
        (error) => { void previous.then(release); throw error },
      )
    },
  }
}

async function tabs(count: number): Promise<Api[]> {
  const out: Api[] = []
  for (let i = 0; i < count; i++) {
    vi.resetModules()
    out.push(await import("../api-fetch"))
  }
  return out
}

function installLocks(locks: unknown) {
  Object.defineProperty(navigator, "locks", { value: locks, configurable: true })
}

beforeEach(() => {
  Object.assign(server, { current: "t0", jar: "t0", revoked: false, sent: [], delayMs: 50, rotations: 0, unavailable: 0 })
  fetchMock.mockClear()
  FakeBroadcastChannel.open = []
  vi.stubGlobal("fetch", fetchMock)
  vi.stubGlobal("BroadcastChannel", FakeBroadcastChannel)
  vi.useFakeTimers()
})

afterEach(() => {
  for (const channel of FakeBroadcastChannel.open) channel.close()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  installLocks(undefined)
})

describe("one refresh shared across tabs", () => {
  it("with Web Locks, tabs that waited for another tab's refresh do not rotate again", async () => {
    installLocks(fakeLocks())
    const [a, b, c] = await tabs(3)
    const all = Promise.all([a.tryRefresh(), b.tryRefresh(), c.tryRefresh()])
    await vi.advanceTimersByTimeAsync(500)
    await expect(all).resolves.toEqual(["ok", "ok", "ok"])
    expect(server.sent).toEqual(["t0"])
    expect(server.rotations).toBe(1)
    expect(server.revoked).toBe(false)
  })

  it("without Web Locks, a tab that heard another tab start waits for its result instead of sending the same token", async () => {
    installLocks(undefined)
    const [a, b] = await tabs(2)
    // b's channel exists before a starts, as in a tab that has been open a while.
    const warm = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(warm).resolves.toBe("ok")
    server.sent = []

    const first = a.tryRefresh()
    await vi.advanceTimersByTimeAsync(1)
    const second = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(10)
    expect(server.sent).toEqual(["t1"])
    await vi.advanceTimersByTimeAsync(500)
    await expect(Promise.all([first, second])).resolves.toEqual(["ok", "ok"])
    expect(server.sent).toEqual(["t1"])
    expect(server.revoked).toBe(false)
  })

  it("a tab whose peer's refresh failed refreshes itself", async () => {
    installLocks(fakeLocks())
    server.unavailable = 1
    const [a, b] = await tabs(2)
    const both = Promise.all([a.tryRefresh(), b.tryRefresh()])
    await vi.advanceTimersByTimeAsync(500)
    await expect(both).resolves.toEqual(["retryable_failed", "ok"])
    expect(server.sent).toEqual(["t0", "t0"])
    expect(server.revoked).toBe(false)
  })

  it("a refresh another tab finished before this one started is not taken as this one's", async () => {
    installLocks(fakeLocks())
    const [a, b] = await tabs(2)
    const warm = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(warm).resolves.toBe("ok")
    const other = a.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(other).resolves.toBe("ok")

    // b heard a's success, but long before it needed a refresh of its own.
    const later = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(later).resolves.toBe("ok")
    expect(server.sent).toEqual(["t0", "t1", "t2"])
    expect(server.revoked).toBe(false)
  })

  it("without Web Locks, later starts cannot extend the wait for a vanished tab", async () => {
    installLocks(undefined)
    const [b] = await tabs(1)
    const warm = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(warm).resolves.toBe("ok")
    server.sent = []

    // A page replaced mid-refresh never says it finished.
    const channel = new FakeBroadcastChannel(b.REFRESH_CHANNEL)
    channel.postMessage({ type: "refresh-start", from: "gone-tab" })
    await vi.advanceTimersByTimeAsync(1)
    const result = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(9_000)
    expect(server.sent).toEqual([])
    channel.postMessage({ type: "refresh-start", from: "another-tab" })
    channel.postMessage({ type: "refresh-start", from: "gone-tab" })
    await vi.advanceTimersByTimeAsync(1_100)
    expect(server.sent).toEqual(["t1"])
    await expect(result).resolves.toBe("ok")
  })

  it("without Web Locks, one successful peer releases the wait even if another tab vanished", async () => {
    installLocks(undefined)
    const [a, b] = await tabs(2)
    const warm = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(warm).resolves.toBe("ok")
    server.sent = []

    const first = a.tryRefresh()
    new FakeBroadcastChannel(b.REFRESH_CHANNEL).postMessage({ type: "refresh-start", from: "gone-tab" })
    await vi.advanceTimersByTimeAsync(1)
    const second = b.tryRefresh()
    await vi.advanceTimersByTimeAsync(100)
    await expect(Promise.all([first, second])).resolves.toEqual(["ok", "ok"])
    expect(server.sent).toEqual(["t1"])
    expect(server.revoked).toBe(false)
  })
})
