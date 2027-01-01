import { describe, expect, it, vi } from "vitest"

vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn() }))

import { apiFetch } from "@/lib/api-fetch"
import { ChatStartError, startAgentChat, type ChatStartRequest, type ChatStartResult } from "@/lib/chat-v5-api"
import { FirstSend } from "../new-chat/first-send"
import { RoomSend } from "../new-chat/room-send"
import { greetingFor, helpLine } from "../new-chat/greeting"

const ok = (over: Partial<ChatStartResult> = {}): ChatStartResult => ({ chat_id: "chat-1", state: "prepared", replayed: false, attachments: [], ...over })
const noSleep = () => Promise.resolve()

describe("greeting (N1)", () => {
  it("greets by local hour and first name", () => {
    expect(greetingFor(19, "Pavel Srba")).toBe("Good evening, Pavel")
    expect(greetingFor(8, "Pavel Srba")).toBe("Good morning, Pavel")
    expect(greetingFor(14, null)).toBe("Good afternoon")
    expect(greetingFor(2, "ops@example.com")).toBe("Working late")
    expect(helpLine("Atlas")).toBe("How can Atlas help?")
  })
})

describe("startAgentChat", () => {
  it("posts JSON with the key to the agent's start route and returns the typed result", async () => {
    vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({ chat_id: "c1", message_id: "m1", state: "sent", replayed: false, attachments: [] }), { status: 201 }))
    const res = await startAgentChat({ workspaceId: "w 1", agentId: "a1", clientRequestId: "cs_abcdefgh", content: "hi", send: true })
    expect(res).toEqual({ chat_id: "c1", message_id: "m1", state: "sent", replayed: false, attachments: [] })
    const [url, init] = vi.mocked(apiFetch).mock.calls.at(-1)!
    expect(url).toBe("/api/v1/agents/a1/chats/start?workspace_id=w%201")
    expect(JSON.parse(String((init as RequestInit).body))).toEqual({ client_request_id: "cs_abcdefgh", content: "hi", send: true, queue_if_busy: true })
  })

  it("carries the created chat and the code on a refusal", async () => {
    vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({ error: "Storage is full.", chat_id: "c9", code: "attachment_failed" }), { status: 507 }))
    const err = await startAgentChat({ workspaceId: "w", agentId: "a", clientRequestId: "cs_abcdefgh", send: false, files: [new File(["x"], "a.txt")] }).catch((e) => e)
    expect(err).toBeInstanceOf(ChatStartError)
    expect(err).toMatchObject({ chatId: "c9", code: "attachment_failed", status: 507, message: "Storage is full." })
  })
})

describe("FirstSend (N5, N5a, N5b)", () => {
  it("a first message queued behind a busy agent opens the chat with its queue item, not a failure", async () => {
    const start = vi.fn(async () => ok({ state: "queued", item_id: "cq_1" }))
    const fs = new FirstSend(start, noSleep)
    await expect(fs.send({ workspaceId: "w", agentId: "a", text: "hello", files: [] })).resolves.toMatchObject({ chatId: "chat-1", messageId: "", notRun: false, queuedItemId: "cq_1" })
    expect(start).toHaveBeenCalledTimes(1)
  })

  it("reads state queued and item_id from a 202", async () => {
    vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({ chat_id: "c1", state: "queued", item_id: "cq_1", replayed: true, attachments: [] }), { status: 202 }))
    await expect(startAgentChat({ workspaceId: "w", agentId: "a", clientRequestId: "cs_abcdefgh", content: "hi", send: true })).resolves.toEqual({ chat_id: "c1", item_id: "cq_1", state: "queued", replayed: true, attachments: [] })
  })

  it("makes nothing before send, and a double send is one request chain with one key", async () => {
    let release!: (r: ChatStartResult) => void
    const start = vi.fn((req: ChatStartRequest) => req.send ? new Promise<ChatStartResult>((r) => { release = r }) : Promise.resolve(ok()))
    const fs = new FirstSend(start, noSleep)
    expect(start).not.toHaveBeenCalled()
    const a = fs.send({ workspaceId: "w", agentId: "a", text: "hello", files: [] })
    const b = fs.send({ workspaceId: "w", agentId: "a", text: "hello", files: [] })
    expect(a).toBe(b)
    await Promise.resolve()
    release(ok({ state: "sent", message_id: "m1" }))
    await expect(a).resolves.toMatchObject({ chatId: "chat-1", messageId: "m1", notRun: false })
    expect(start).toHaveBeenCalledTimes(1)
    expect(start.mock.calls[0][0]).toMatchObject({ send: true, content: "hello", clientRequestId: fs.requestKey })
  })

  it("stores the file, imports the workbook into a Sheet on the new chat, then sends naming the file", async () => {
    const start = vi.fn(async (req: ChatStartRequest) => req.send
      ? ok({ state: "sent", message_id: "m1" })
      : ok({ attachments: [{ id: "x", storage: "blob", filename: req.files![0].name, size: 3, path: `attachments/chat-1/x/${req.files![0].name}`, agent_path: "" }] }))
    const importWorkbook = vi.fn(async () => "sheet-page-1")
    const book = new File(["xls"], "Budget.xlsx")
    const fs = new FirstSend(start, noSleep)
    const result = await fs.send({ workspaceId: "w", agentId: "a", text: "Check this", files: [book], importWorkbook })
    expect(importWorkbook).toHaveBeenCalledWith("chat-1", book, undefined)
    expect(result.sheetPageIds).toEqual(["sheet-page-1"])
    const keys = new Set(start.mock.calls.map((c) => c[0].clientRequestId))
    expect(keys.size).toBe(1)
    expect(start.mock.calls[0][0]).toMatchObject({ send: false, files: [book] })
    expect(start.mock.calls[1][0].content).toContain("attachments/chat-1/x/Budget.xlsx")
  })

  it("after a failure resumes with the same key without storing or importing again", async () => {
    let sendCalls = 0
    const start = vi.fn(async (req: ChatStartRequest) => {
      if (!req.send) return ok({ attachments: [{ id: "1", storage: "blob", filename: "a.xlsx", size: 1, path: "attachments/chat-1/1/a.xlsx", agent_path: "" }] })
      sendCalls++
      if (sendCalls === 1) throw new ChatStartError("The agent is busy.", 409, "agent_busy", "chat-1")
      return ok({ state: "sent", message_id: "m1" })
    })
    const importWorkbook = vi.fn(async () => "p1")
    const file = new File(["1"], "a.xlsx")
    const fs = new FirstSend(start, noSleep)
    await expect(fs.send({ workspaceId: "w", agentId: "a", text: "x", files: [file], importWorkbook })).rejects.toMatchObject({ code: "agent_busy" })
    const key = fs.requestKey
    expect(fs.createdChatId).toBe("chat-1")
    await expect(fs.send({ workspaceId: "w", agentId: "a", text: "x", files: [file], importWorkbook })).resolves.toMatchObject({ messageId: "m1" })
    expect(fs.requestKey).toBe(key)
    expect(start.mock.calls.filter((c) => !c[0].send)).toHaveLength(1)
    expect(importWorkbook).toHaveBeenCalledTimes(1)
  })

  it.each([
    ["a sign-in page", () => new Response("<html>Sign in</html>", { status: 200 }), /a\.csv is not attached \(the answer didn't come from Crewship; sign in again or check your proxy\)/],
    ["an answer without the file", () => new Response(JSON.stringify({ chat_id: "c1", state: "prepared", attachments: [] }), { status: 201 }), /a\.csv is not attached/],
  ])("sends no message when the file's upload got %s, and the next Send attaches it", async (_name, answer, message) => {
    const sent: string[] = []
    let uploads = 0
    vi.mocked(apiFetch).mockImplementation(async (_url, init) => {
      const body = (init as RequestInit).body
      if (body instanceof FormData) return ++uploads === 1 ? answer() : new Response(JSON.stringify({ chat_id: "c1", state: "prepared", attachments: [{ id: "1", filename: "a.csv", path: "attachments/c1/1/a.csv" }] }), { status: 201 })
      sent.push(JSON.parse(String(body)).content)
      return new Response(JSON.stringify({ chat_id: "c1", message_id: "m1", state: "sent", attachments: [] }), { status: 201 })
    })
    const fs = new FirstSend(undefined, noSleep)
    const input = { workspaceId: "w", agentId: "a", text: "Read it", files: [new File(["x"], "a.csv")] }
    const failure = await fs.send(input).catch((e) => e)
    expect(failure).toBeInstanceOf(ChatStartError)
    expect(failure.message).toMatch(message)
    expect(sent).toEqual([])
    await expect(fs.send(input)).resolves.toMatchObject({ messageId: "m1" })
    expect(sent).toHaveLength(1)
    expect(sent[0]).toContain("attachments/c1/1/a.csv")
  })

  it("asks again while the server is still sending", async () => {
    const start = vi.fn<(req: ChatStartRequest) => Promise<ChatStartResult>>()
      .mockResolvedValueOnce(ok({ state: "sending" }))
      .mockResolvedValueOnce(ok({ state: "sent", message_id: "m1", replayed: true }))
    const fs = new FirstSend(start, noSleep)
    await expect(fs.send({ workspaceId: "w", agentId: "a", text: "x", files: [] })).resolves.toMatchObject({ messageId: "m1" })
    expect(start).toHaveBeenCalledTimes(2)
    expect(start.mock.calls[0][0].clientRequestId).toBe(start.mock.calls[1][0].clientRequestId)
  })

  it("a new agent gets a new key", async () => {
    const start = vi.fn(async () => { throw new ChatStartError("down", 502, "not_sent", null) })
    const fs = new FirstSend(start, noSleep)
    await fs.send({ workspaceId: "w", agentId: "a", text: "x", files: [] }).catch(() => {})
    const first = fs.requestKey
    await fs.send({ workspaceId: "w", agentId: "b", text: "x", files: [] }).catch(() => {})
    expect(fs.requestKey).not.toBe(first)
  })
})

describe("RoomSend (N3, N4)", () => {
  it("creates a group once and retries the message with the same client id", async () => {
    let messages = 0
    const request = vi.fn(async (_w: string, path: string, _body?: unknown) => {
      if (path === "conversations") return { id: "room-1" }
      if (path.endsWith("/messages") && ++messages === 1) throw new Error("Unable to complete request (503). Please retry.")
      return {}
    })
    const rs = new RoomSend(request as never)
    const target = { kind: "group" as const, title: "Dana, Eli", memberIds: ["u2", "u3"] }
    await expect(rs.send("w", target, "hi")).rejects.toThrow()
    await expect(rs.send("w", target, "hi")).resolves.toEqual({ roomId: "room-1", sentMessage: true })
    expect(request.mock.calls.filter((c) => c[1] === "conversations")).toHaveLength(1)
    const ids = request.mock.calls.filter((c) => String(c[1]).endsWith("/messages")).map((c) => (c[2] as { client_id: string }).client_id)
    expect(ids).toHaveLength(2)
    expect(ids[0]).toBe(ids[1])
  })

  it("makes a public channel with agents, and a private channel with its members and no agents (N4)", async () => {
    const request = vi.fn(async (_w: string, path: string, _body?: unknown) => (path === "conversations" ? { id: "c" } : {}))
    await new RoomSend(request as never).send("w", { kind: "channel", name: "launch", visibility: "public", agentIds: ["a1"] }, "")
    expect(request.mock.calls[0][2]).toEqual({ title: "launch", kind: "channel", member_ids: [], client_id: expect.any(String) })
    expect(request.mock.calls[1][1]).toBe("conversations/c/agents")
    expect(request).toHaveBeenCalledTimes(2)

    request.mockClear()
    await new RoomSend(request as never).send("w", { kind: "channel", name: " board ", visibility: "private", agentIds: ["a1"], memberIds: ["u2", "u3"] }, "hello")
    expect(request.mock.calls[0][2]).toEqual({ title: "board", kind: "channel", visibility: "private", member_ids: ["u2", "u3"], client_id: expect.any(String) })
    expect(request.mock.calls.some((c) => String(c[1]).endsWith("/agents"))).toBe(false)
  })

  const base = { kind: "channel" as const, name: "launch", visibility: "public" as const, agentIds: ["a1"] }
  it.each([
    ["visibility", base, { ...base, visibility: "private" as const, agentIds: [], memberIds: [] }],
    ["name", base, { ...base, name: "board" }],
    ["agents", base, { ...base, agentIds: [] }],
    ["members", { ...base, visibility: "private" as const, memberIds: ["u2"] }, { ...base, visibility: "private" as const, memberIds: ["u3"] }],
    ["kind", base, { kind: "group" as const, title: "Dana", memberIds: ["u2"] }],
    ["group members", { kind: "group" as const, title: "Dana", memberIds: ["u2"] }, { kind: "group" as const, title: "Eli", memberIds: ["u3"] }],
    ["person", { kind: "person" as const, userId: "u2" }, { kind: "person" as const, userId: "u3" }],
  ])("a changed %s after a failed first message goes to a room of its own", async (_what, first, second) => {
    let rooms = 0
    let failed = false
    const request = vi.fn(async (_w: string, path: string, _body?: unknown) => {
      if (path === "conversations" || path === "conversations/direct") return { id: `room-${++rooms}` }
      if (path.endsWith("/messages") && !failed) { failed = true; throw new Error("connection lost") }
      return {}
    })
    const rs = new RoomSend(request as never)
    await expect(rs.send("w", first, "hi")).rejects.toThrow()
    const key = rs.requestKey
    await expect(rs.send("w", second, "hi")).resolves.toEqual({ roomId: "room-2", sentMessage: true })
    expect(rs.requestKey).not.toBe(key)
    const sent = request.mock.calls.filter((c) => String(c[1]).endsWith("/messages"))
    expect(sent.map((c) => c[1])).toEqual(["conversations/room-1/messages", "conversations/room-2/messages"])
    expect((sent[1][2] as { client_id: string }).client_id).toBe(rs.requestKey)
  })
})
