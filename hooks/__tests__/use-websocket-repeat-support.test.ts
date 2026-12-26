import { act, renderHook } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { REPEAT_ANSWER_MS, useWebSocket } from "@/hooks/use-websocket"

let sockets: Socket[] = []
class Socket {
  static CONNECTING = 0
  static OPEN = 1
  static CLOSING = 2
  static CLOSED = 3
  readyState = 0
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onclose: ((event: { code: number; reason: string }) => void) | null = null
  onerror: (() => void) | null = null
  sent: string[] = []
  constructor(public url: string) { sockets.push(this) }
  send(data: string) { this.sent.push(data) }
  close(code = 1006, reason = "") { this.readyState = Socket.CLOSED; this.onclose?.({ code, reason }) }
  open() { this.readyState = Socket.OPEN; this.onopen?.() }
  pong(payload: unknown) { this.onmessage?.({ data: JSON.stringify({ type: "pong", payload }) }) }
}

beforeEach(() => {
  sockets = []
  vi.useFakeTimers()
  vi.stubGlobal("WebSocket", Socket)
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

async function connect(onRepeatSupport?: (supported: boolean | null) => void) {
  const view = renderHook(() => useWebSocket({ url: "ws://localhost/ws", getToken: async () => "token", onRepeatSupport }))
  await act(async () => {})
  act(() => sockets[0].open())
  return view
}
const pings = (socket: Socket) => socket.sent.filter((frame) => JSON.parse(frame).type === "ping").length

it.each([
  [{ client_message_id_dedupe: true }, true],
  [{ client_message_id_dedupe: false }, false],
  [null, false],
])("asks a new connection whether it recognises repeats; %j means %s", async (payload, supported) => {
  const told = vi.fn()
  await connect(told)
  expect(pings(sockets[0])).toBe(1)
  expect(told).toHaveBeenLastCalledWith(null)
  act(() => sockets[0].pong(payload))
  expect(told).toHaveBeenLastCalledWith(supported)
  const calls = told.mock.calls.length
  act(() => { vi.advanceTimersByTime(REPEAT_ANSWER_MS * 2) })
  expect(told).toHaveBeenCalledTimes(calls)
})

it("takes no answer in time as no", async () => {
  const told = vi.fn()
  await connect(told)
  act(() => { vi.advanceTimersByTime(REPEAT_ANSWER_MS - 1) })
  expect(told).toHaveBeenLastCalledWith(null)
  act(() => { vi.advanceTimersByTime(1) })
  expect(told).toHaveBeenLastCalledWith(false)
})

it("forgets the answer with its connection and asks the next one", async () => {
  const told = vi.fn()
  await connect(told)
  act(() => sockets[0].pong({ client_message_id_dedupe: true }))
  act(() => sockets[0].close())
  expect(told).toHaveBeenLastCalledWith(null)
  await act(async () => { await vi.advanceTimersByTimeAsync(5_000) })
  expect(sockets).toHaveLength(2)
  act(() => sockets[1].open())
  expect(pings(sockets[1])).toBe(1)
  expect(told).toHaveBeenLastCalledWith(null)
  act(() => sockets[1].pong(null))
  expect(told).toHaveBeenLastCalledWith(false)
})

it("sends no ping when nobody asks", async () => {
  await connect()
  expect(pings(sockets[0])).toBe(0)
})
