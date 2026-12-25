import { beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))

import { chatCraftApp, forgetOpenedChatDocuments, openChatDocument, shareChatDocument } from "../chat-document"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))
const args = { workspaceId: "ws", agentId: "a1", chatId: "chat1", attachmentId: "at1", retryMs: 0 }

beforeEach(() => { api.fetch.mockReset(); forgetOpenedChatDocuments() })

describe("a chat file's own document", () => {
  it("names the application each kind of file opens in", () => {
    expect(chatCraftApp("a.XLSX")).toEqual({ id: "gridcraft", label: "Sheet", opens: true })
    expect(chatCraftApp("a.csv")).toMatchObject({ id: "gridcraft", opens: false })
    expect(chatCraftApp("a.docx")).toEqual({ id: "wordcraft", label: "Word", opens: true })
    expect(chatCraftApp("a.DOC")).toMatchObject({ id: "wordcraft", opens: true })
    expect(chatCraftApp("a.dxf")).toMatchObject({ id: "cadcraft", opens: true })
    expect(chatCraftApp("a.figcraft")).toMatchObject({ id: "figcraft", opens: true })
    expect(chatCraftApp("a.PPTX")).toEqual({ id: "deckcraft", label: "Presentation", opens: true })
    expect(chatCraftApp("a.ppt")).toMatchObject({ id: "deckcraft", opens: false })
    expect(chatCraftApp("a.pptm")).toMatchObject({ id: "deckcraft", opens: false })
    expect(chatCraftApp("a.PDF")).toEqual({ id: "pdfcraft", label: "PDF", opens: true })
    expect(chatCraftApp("a.png")).toBeNull()
  })

  it("asks the chat's route, waits while it is being made, and answers the same document after", async () => {
    api.fetch
      .mockImplementationOnce(() => json({ code: "preparing", error: "This document is still being prepared." }, 409))
      .mockImplementationOnce(() => json({ page_id: "p1", slug: "chat-p1", application: "cadcraft", state: "ready", shared: false }))
    expect(await openChatDocument(args)).toEqual({ pageId: "p1", application: "cadcraft" })
    expect(api.fetch.mock.calls[0][0]).toBe("/api/v1/agents/a1/chats/chat1/attachments/at1/document?workspace_id=ws")
    expect(api.fetch.mock.calls[0][1]).toMatchObject({ method: "POST" })
    expect(await openChatDocument(args)).toEqual({ pageId: "p1", application: "cadcraft" })
    expect(api.fetch).toHaveBeenCalledTimes(2)
  })

  it("turns a refusal into the quiet reason for the preview", async () => {
    api.fetch.mockImplementationOnce(() => json({ code: "app_off", error: "CAD isn't turned on." }, 409))
    expect(await openChatDocument(args)).toEqual({ code: "app_off", reason: "CAD isn't turned on — showing a preview" })
  })

  it("shares it as an artifact only through its own action", async () => {
    api.fetch.mockImplementationOnce(() => json({ page_id: "p1", slug: "chat-p1", application: "gridcraft", state: "ready", shared: true }))
    expect(await shareChatDocument(args)).toEqual({ pageId: "p1" })
    expect(api.fetch.mock.calls[0][0]).toBe("/api/v1/agents/a1/chats/chat1/attachments/at1/document/share?workspace_id=ws")
  })

  it("asks before it shares a Sheet with formulas Crewship cannot calculate, and again about a newer version", async () => {
    const refused = (version: string) => () => json({ code: "share_unconfirmed", error: "Crewship cannot calculate Sheet1!B1.", version }, 409)
    const confirm = vi.fn().mockResolvedValue(true)
    api.fetch.mockImplementationOnce(refused("2")).mockImplementationOnce(refused("3")).mockImplementationOnce(() => json({ page_id: "p1" }))
    expect(await shareChatDocument({ ...args, confirm })).toEqual({ pageId: "p1" })
    expect(confirm).toHaveBeenCalledTimes(2)
    expect(api.fetch.mock.calls.slice(1).map(([, init]) => JSON.parse(init.body))).toEqual([{ share_anyway: "2" }, { share_anyway: "3" }])
    api.fetch.mockReset().mockImplementationOnce(refused("3"))
    expect(await shareChatDocument({ ...args, confirm: async () => false })).toEqual({ error: "" })
    expect(api.fetch).toHaveBeenCalledTimes(1)
  })
})
