import { describe, expect, it } from "vitest"

import {
  formatModelRetry,
  parseMessageAttachments,
  parseMessageQueued,
  parseModelRetry,
  parseQueueActionResult,
  parseQueueState,
  privateChannelBody,
  queuedSendFrame,
  queueRemoveFrame,
  waitsForCredential,
} from "@/lib/chat-v5-api"

describe("model_retry", () => {
  const now = new Date("2026-12-02T10:00:00.000Z")

  it("formats the Claude retry with status, reason, countdown and attempts", () => {
    const retry = parseModelRetry({
      type: "model_retry",
      metadata: { runtime: "claude_code", attempt: 2, max_attempts: 5, delay_ms: 4000, retry_at: "2026-12-02T10:00:04.000Z", reason: "overloaded", status: 503 },
    })
    expect(retry).toBeDefined()
    expect(formatModelRetry(retry!, now)).toBe("Claude Code can't reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5")
  })

  it("formats a Codex reconnect that only knows attempt and maximum", () => {
    const retry = parseModelRetry({ type: "model_retry", metadata: { runtime: "codex", attempt: 3, max_attempts: 5, reason: "reconnecting", status: 0 } })
    expect(formatModelRetry(retry!, now)).toBe("Codex can't reach the model API (reconnecting). Retrying · attempt 3 of 5")
  })

  it("formats an OpenCode retry without a known maximum", () => {
    const retry = parseModelRetry({ type: "model_retry", metadata: { runtime: "opencode", attempt: 1, max_attempts: 0, retry_at: "2026-12-02T10:00:10.000Z", reason: "rate_limit", status: 429 } })
    expect(formatModelRetry(retry!, now)).toBe("OpenCode can't reach the model API (429 · rate limit). Retrying in 10 s · attempt 1")
  })

  it("ignores other events and junk", () => {
    expect(parseModelRetry({ type: "system", metadata: {} })).toBeUndefined()
    expect(parseModelRetry({ type: "model_retry" })).toBeUndefined()
    const retry = parseModelRetry({ type: "model_retry", metadata: { attempt: -1, status: "x", retry_at: "nope" } })
    expect(retry).toMatchObject({ attempt: 0, status: 0 })
    expect(retry?.retryAt).toBeUndefined()
  })
})

describe("queue frames", () => {
  it("parses queue_updated with items, paused flag and credential waits", () => {
    const state = parseQueueState({
      chat_id: "c1",
      paused: true,
      items: [
        { id: "cq_1", chat_id: "c1", user_id: "u2", content: "hi", attachments: [{ name: "a.png", path: "attachments/c1/x/a.png" }], position: 1, state: "paused", created_at: "2026-12-02T10:00:00Z" },
        { id: "bad", state: "exploded" },
      ],
      credential_waits: [{ chat_id: "c1", message_id: "m1", user_id: "u1", agent_id: "a1", provider: "ANTHROPIC", state: "waiting", created_at: "2026-12-02T10:00:00Z" }],
    })
    expect(state?.paused).toBe(true)
    expect(state?.items).toHaveLength(1)
    expect(state?.items[0]).toMatchObject({ id: "cq_1", userId: "u2", state: "paused", attachments: [{ name: "a.png" }] })
    expect(state?.credentialWaits[0]).toMatchObject({ messageId: "m1", provider: "ANTHROPIC", state: "waiting" })
    expect(parseQueueState("not json")).toBeUndefined()
  })

  it("parses the sender ack and action results", () => {
    expect(parseMessageQueued({ session_id: "c1", item_id: "cq_1", position: 2, receipt_id: "r" })).toEqual({ sessionId: "c1", itemId: "cq_1", position: 2, receiptId: "r" })
    expect(parseQueueActionResult({ session_id: "c1", item_id: "cq_1", action: "queue_remove", ok: false, error: "not_author" })).toMatchObject({ ok: false, error: "not_author" })
    expect(parseQueueActionResult({ action: "other" })).toBeUndefined()
  })

  it("builds frames the server reads", () => {
    const send = queuedSendFrame("c1", "next")
    expect(send.type).toBe("send_message")
    expect(send.channel).toBe("session:c1")
    expect(JSON.parse(send.payload)).toEqual({ session_id: "c1", content: "next", queue_if_busy: true, defer_on_missing_credential: true, native_attachments: true, stream_reasoning: true })
    expect(JSON.parse(queueRemoveFrame("c1", "cq_1", "q1").payload)).toEqual({ session_id: "c1", item_id: "cq_1", request_id: "q1" })
  })

  it("promises an answer only when the server recorded the wait", () => {
    expect(waitsForCredential({ waiting_for_credential: true })).toBe(true)
    expect(waitsForCredential({ waiting_for_credential: false })).toBe(false)
    expect(waitsForCredential({ waiting_for_credential: "true" })).toBe(false)
    expect(waitsForCredential(undefined)).toBe(false)
  })
})

describe("V15 message attachments", () => {
  it("reads the saved message's attachments and drops malformed or foreign links", () => {
    const list = parseMessageAttachments({
      attachments: [
        { id: "att-1", filename: "screen.png", content_type: "image/png", size_bytes: 12, path: "attachments/c/att-1/screen.png", preview_url: "/api/v1/agents/a/chats/c/attachments/att-1" },
        { id: "att-2", preview_url: "https://evil.test/x" },
        "junk",
      ],
    })
    expect(list).toEqual([{ id: "att-1", filename: "screen.png", content_type: "image/png", size_bytes: 12, path: "attachments/c/att-1/screen.png", preview_url: "/api/v1/agents/a/chats/c/attachments/att-1" }])
    expect(parseMessageAttachments(undefined)).toEqual([])
  })
})

describe("N4 private channel", () => {
  it("creates a channel with private visibility", () => {
    expect(privateChannelBody(" Leads ", ["u1"])).toEqual({ kind: "channel", visibility: "private", title: "Leads", member_ids: ["u1"] })
  })
})
