import { beforeEach, describe, expect, it, vi } from "vitest"

const { apiFetch } = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch }))

import { answerAgain, editLastMessage, fetchContextSummary, rerunConflictMessage } from "@/lib/chat-v5-api"

const target = { agentId: "agent-1", chatId: "chat-1", workspaceId: "ws 1" }
const accepted = { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-u", superseded_message_ids: ["msg-a"], revision: "5:sup" }

function json(status: number, body: unknown, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } })
}

beforeEach(() => { apiFetch.mockReset() })

describe("chat v5 rerun client", () => {
  it("posts answer-again with the turn, the revision and an Idempotency-Key, and returns the 202", async () => {
    apiFetch.mockResolvedValueOnce(json(202, accepted))
    const result = await answerAgain(target, "msg-a", "4:a", { idempotencyKey: "key-1" })
    expect(result).toEqual({ ok: true, accepted, replayed: false })
    const [url, init] = apiFetch.mock.calls[0]
    expect(url).toBe("/api/v1/agents/agent-1/chats/chat-1/answer-again?workspace_id=ws%201")
    expect(init.method).toBe("POST")
    expect(init.headers["Idempotency-Key"]).toBe("key-1")
    expect(JSON.parse(init.body)).toEqual({ turn_id: "msg-a", expected_revision: "4:a" })
  })

  it("returns a 409 with its reason and a clear message, without retrying", async () => {
    apiFetch.mockResolvedValueOnce(json(409, { error: "changed", reason: "conversation_changed", revision: "6:b" }))
    const result = await editLastMessage(target, "msg-u", "new text", undefined, { idempotencyKey: "key-2" })
    expect(result.ok).toBe(false)
    if (result.ok) return
    expect(result.status).toBe(409)
    expect(result.conflict?.reason).toBe("conversation_changed")
    expect(result.message).toBe(rerunConflictMessage({ error: "changed", reason: "conversation_changed" }))
    expect(apiFetch).toHaveBeenCalledTimes(1)
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({ message_id: "msg-u", content: "new text" })
  })

  it("retries a lost request and a 503 with the same Idempotency-Key", async () => {
    apiFetch
      .mockRejectedValueOnce(new TypeError("network down"))
      .mockResolvedValueOnce(json(503, { error: "still starting", code: "rerun_pending" }))
      .mockResolvedValueOnce(json(202, accepted, { "Idempotent-Replayed": "true" }))
    const result = await answerAgain(target, "msg-a", undefined, { retryDelayMs: 0 })
    expect(result).toEqual({ ok: true, accepted, replayed: true })
    const keys = apiFetch.mock.calls.map(([, init]) => init.headers["Idempotency-Key"])
    expect(keys).toHaveLength(3)
    expect(new Set(keys).size).toBe(1)
    expect(keys[0]).toBeTruthy()
  })

  it("gives up after the retries with the last message", async () => {
    apiFetch.mockImplementation(async () => { throw new TypeError("network down") })
    const result = await answerAgain(target, "msg-a", undefined, { retries: 1, retryDelayMs: 0 })
    expect(result.ok).toBe(false)
    expect(apiFetch).toHaveBeenCalledTimes(2)
  })

  it("reads the context summary", async () => {
    apiFetch.mockResolvedValueOnce(json(200, { available: true, summarized_messages: 3, summary: "s" }))
    await expect(fetchContextSummary({ agentId: "a", chatId: "c" })).resolves.toEqual({ available: true, summarized_messages: 3, summary: "s" })
    expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/agents/a/chats/c/context-summary")
  })
})
