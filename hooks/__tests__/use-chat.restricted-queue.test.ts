import { act, renderHook, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const { send, request, warning } = vi.hoisted(() => ({ send: vi.fn(), request: vi.fn(), warning: vi.fn() }))
vi.mock("@/hooks/use-websocket", () => ({ useWebSocket: () => ({ status: "connected", send, disconnect: vi.fn(), reconnect: vi.fn() }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request, AUTH_EVENT: "auth:session-expired" }))
vi.mock("@/lib/toast", () => ({ toast: { warning, error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { RESTRICTED_STILL_ANSWERING, useChat } from "@/hooks/use-chat"

beforeEach(() => {
  vi.clearAllMocks()
  vi.stubGlobal("requestAnimationFrame", () => 1)
  vi.stubGlobal("cancelAnimationFrame", () => {})
})

describe("sendOrQueue", () => {
  it("explains instead of queueing a second send in a restricted chat (no socket, no queue)", async () => {
    request.mockResolvedValue({ ok: true, body: { getReader: () => ({ read: () => new Promise(() => {}) }) } })
    const { result } = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "private", workspaceId: "workspace", executionProfile: "restricted" }))
    act(() => { expect(result.current.sendOrQueue("first")).toBe(true) })
    await waitFor(() => expect(result.current.isStreaming).toBe(true))
    act(() => { expect(result.current.sendOrQueue("second")).toBe(false) })
    expect(warning).toHaveBeenCalledWith(RESTRICTED_STILL_ANSWERING)
    expect(request).toHaveBeenCalledTimes(1)
    expect(send.mock.calls.some(c => c[0]?.type === "send_message")).toBe(false)
  })

  it("restricted 409 uses the same explanation", async () => {
    request.mockResolvedValue({ ok: false, status: 409 })
    const { result } = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "private", workspaceId: "workspace", executionProfile: "restricted" }))
    act(() => { result.current.sendOrQueue("again") })
    await waitFor(() => expect(result.current.turns.some(t => t.parts.some(p => p.content === RESTRICTED_STILL_ANSWERING))).toBe(true))
  })

  it("queues with queue_if_busy over the socket while a trusted chat is answering", () => {
    const { result } = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "trusted", workspaceId: "workspace", executionProfile: "trusted" }))
    act(() => { result.current.sendOrQueue("first") })
    expect(result.current.isStreaming).toBe(true)
    act(() => { expect(result.current.sendOrQueue("second")).toBe(true) })
    const frames = send.mock.calls.map(c => c[0]).filter(f => f?.type === "send_message")
    expect(frames).toHaveLength(2)
    expect(JSON.parse(frames[1].payload)).toMatchObject({ session_id: "trusted", content: "second", queue_if_busy: true, defer_on_missing_credential: true })
    expect(JSON.parse(frames[0].payload).queue_if_busy).toBeUndefined()
  })
})
