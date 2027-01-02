import { beforeEach, describe, expect, it, vi } from "vitest"
const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch }))
import { loadChatHistory } from "../use-chat-history"
import { parseChatRunState, isStaleRevision, isNewerRevision } from "@/lib/chat-run-state"

function respond(status: number, body: unknown, headers: Record<string, string> = {}) {
  return new Response(typeof body === "string" ? body : JSON.stringify(body), { status, headers })
}
const request = (confirmed = false) => loadChatHistory({ sessionSegment: "c1", workspaceId: "w1", sourceWasConfirmed: () => confirmed, isCancelled: () => false, backoffMs: () => 0 })

beforeEach(() => apiFetch.mockReset())

describe("loadChatHistory", () => {
  it("reads messages, revision and run state", async () => {
    apiFetch.mockResolvedValue(respond(200, { messages: [{ id: "m1", role: "user", content: "hi", ts: "2026-12-02T10:00:00Z" }], revision: 3, last_message_id: "m1", run_state: { status: "running", run_id: "r1", revision: 3, partial_saved: false } }))
    const result = await request()
    expect(result).toMatchObject({ kind: "ok", revision: 3, runState: { status: "running", runId: "r1", revision: 3, partialSaved: false } })
    expect(result?.kind === "ok" && result.messages).toHaveLength(1)
  })

  it("treats an empty list as a legitimate empty chat", async () => {
    apiFetch.mockResolvedValue(respond(200, { messages: [], revision: 0, run_state: { status: "idle", revision: 0 } }))
    expect(await request()).toMatchObject({ kind: "ok", messages: [], revision: 0 })
  })

  it("reports a coded server read error with its request id after retries, never an empty chat", async () => {
    apiFetch.mockImplementation(async () => respond(500, { error: "Couldn't load this conversation", code: "chat_history_unavailable", request_id: "req_1" }))
    const result = await request()
    expect(result).toMatchObject({ kind: "error", status: 500, code: "chat_history_unavailable", requestId: "req_1" })
    expect(apiFetch).toHaveBeenCalledTimes(3)
  })

  it("takes the request id from the header when the body has none, and treats a network error as an error", async () => {
    apiFetch.mockImplementationOnce(async () => respond(502, "bad gateway", { "X-Request-Id": "req_h" }))
    apiFetch.mockImplementationOnce(async () => { throw new TypeError("offline") })
    apiFetch.mockImplementationOnce(async () => respond(502, "bad gateway", { "X-Request-Id": "req_h" }))
    expect(await request()).toMatchObject({ kind: "error", requestId: "req_h" })
  })

  it("recovers when a retry succeeds", async () => {
    apiFetch.mockImplementationOnce(async () => respond(503, {}))
    apiFetch.mockImplementationOnce(async () => respond(200, { messages: [] }))
    expect(await request()).toMatchObject({ kind: "ok", messages: [] })
  })

  it("separates not found from denied", async () => {
    apiFetch.mockImplementation(async () => respond(404, { error: "Chat not found" }))
    expect(await request(false)).toEqual({ kind: "not_found" })
    expect(await request(true)).toEqual({ kind: "denied" })
    apiFetch.mockImplementation(async () => respond(403, {}))
    expect(await request(false)).toEqual({ kind: "denied" })
  })

  it("returns null once cancelled", async () => {
    apiFetch.mockImplementation(async () => respond(500, {}))
    expect(await loadChatHistory({ sessionSegment: "c1", workspaceId: "w1", sourceWasConfirmed: () => false, isCancelled: () => true })).toBeNull()
  })
})

describe("chat run state helpers", () => {
  it("parses only known statuses", () => {
    expect(parseChatRunState({ status: "interrupted", partial_saved: true, revision: 4 })).toEqual({ status: "interrupted", partialSaved: true, revision: 4, runId: undefined, lastMessageId: undefined })
    expect(parseChatRunState({ status: "weird" })).toBeNull()
    expect(parseChatRunState(null)).toBeNull()
  })
  it("compares revisions only when both are known", () => {
    expect(isNewerRevision(2, 1)).toBe(true)
    expect(isNewerRevision(2, undefined)).toBe(false)
    expect(isStaleRevision(1, 2)).toBe(true)
    expect(isStaleRevision(undefined, 2)).toBe(false)
  })
})
