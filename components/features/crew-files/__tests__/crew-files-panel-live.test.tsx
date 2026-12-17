import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, render, screen, waitFor } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
const rt = vi.hoisted(() => ({ listeners: new Map<string, Set<(e: { payload: Record<string, unknown>; channel?: string }) => void>>(), channels: [] as (string | null)[] }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))
vi.mock("@/hooks/use-realtime", async () => {
  const { useEffect, useRef } = await import("react")
  return {
    useRealtimeChannelSafe: (channel: string | null) => { rt.channels.push(channel) },
    useRealtimeEventSafe: (type: string, cb: (e: { payload: Record<string, unknown>; channel?: string }) => void) => {
      const ref = useRef(cb)
      ref.current = cb
      useEffect(() => {
        const fn = (e: { payload: Record<string, unknown>; channel?: string }) => ref.current(e)
        const set = rt.listeners.get(type) ?? new Set()
        set.add(fn); rt.listeners.set(type, set)
        return () => { set.delete(fn) }
      }, [type])
    },
  }
})

import { CrewFilesPanel } from "../crew-files-panel"
import { CrewSharedFiles } from "@/components/features/chat/v5/panel/tabs/crew-shared-files"
import { announceChatAttachments } from "@/hooks/use-files-live"

const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } }))
const emit = (type: string, payload: Record<string, unknown>, channel?: string) => act(() => { for (const fn of rt.listeners.get(type) ?? []) fn({ payload, channel }) })
const calls = (part: string) => api.fetch.mock.calls.filter(([u]) => String(u).includes(part)).length
const later = { timeout: 2500 }

let runStatus = "RUNNING"
function server() {
  api.fetch.mockImplementation((url: string) => {
    if (url.includes("/chats/chat1/attachments?")) return json([])
    if (url.includes("/shared-files?")) return json({ files: [{ id: "f1", filename: "Plan.csv", content_type: "text/csv", size_bytes: 1, created_at: "2026-12-16T09:00:00Z" }] })
    if (url.includes("/files/activity")) return json([])
    if (url.includes("/chats?")) return json([], 200, { "X-Total-Count": "0" })
    if (url.includes("/runs?") && url.includes("chat_id=chat1")) return json([{ id: "run1", chat_id: "chat1", status: runStatus, started_at: new Date().toISOString() }])
    if (url.includes("/runs?")) return json([])
    if (url.includes("subdir=scout")) return json([], 200, { "X-Crewship-Folder-Actions": "read,write" })
    return json([])
  })
}
const panel = () => render(<CrewFilesPanel workspaceId="ws" crewId="c1" agentSlug="scout" agentName="Scout" agentId="a1" chatId="chat1" />)

beforeEach(() => { api.fetch.mockReset(); rt.listeners.clear(); rt.channels.length = 0; runStatus = "RUNNING"; server() })

describe("the chat Files panel stays current", () => {
  it("listens on the crew channel for the agent's file writes", async () => {
    panel()
    await waitFor(() => expect(rt.channels).toContain("crew:c1"))
  })

  it("flips a running run to finished when the run completes", async () => {
    panel()
    expect(await screen.findByTestId("crew-files-pill")).toHaveTextContent(/Running/i)
    runStatus = "COMPLETED"
    emit("run.completed", { run_id: "run1", agent_id: "a1", status: "COMPLETED" })
    await waitFor(() => expect(screen.queryByTestId("crew-files-pill")?.textContent ?? "").not.toMatch(/Running/i), later)
  })

  it("refetches runs and attachments once per burst of this agent's events, and ignores other agents", async () => {
    panel()
    await waitFor(() => expect(calls("chat_id=chat1")).toBe(1))
    const attachments = calls("/chats/chat1/attachments?")
    emit("run.started", { run_id: "x", agent_id: "other" })
    emit("file.event", { agent: "someone", path: "someone/a.txt" })
    emit("run.started", { run_id: "run2", agent_id: "a1" })
    emit("file.event", { agent: "scout", path: "scout/runs/run2/out.csv" })
    emit("run.failed", { run_id: "run2", agent_id: "a1" })
    await waitFor(() => expect(calls("chat_id=chat1")).toBe(2), later)
    expect(calls("/chats/chat1/attachments?")).toBe(attachments + 1)
    await new Promise(r => setTimeout(r, 700))
    expect(calls("chat_id=chat1")).toBe(2)
  })

  it("refetches attachments when the composer stores one in this chat, not another", async () => {
    panel()
    await waitFor(() => expect(calls("/chats/chat1/attachments?")).toBe(1))
    act(() => announceChatAttachments("chat-other"))
    await new Promise(r => setTimeout(r, 700))
    expect(calls("/chats/chat1/attachments?")).toBe(1)
    act(() => announceChatAttachments("chat1"))
    await waitFor(() => expect(calls("/chats/chat1/attachments?")).toBe(2), later)
  })

  it("refetches attachments when a file of this chat is saved in its Craft application, not another chat's", async () => {
    panel()
    await waitFor(() => expect(rt.channels).toContain("chat-hints:chat1"))
    await waitFor(() => expect(calls("/chats/chat1/attachments?")).toBe(1))
    emit("chat.attachments_changed", { contract_version: 1 }, "chat-hints:chat-other")
    await new Promise(r => setTimeout(r, 700))
    expect(calls("/chats/chat1/attachments?")).toBe(1)
    emit("chat.attachments_changed", { contract_version: 1 }, "chat-hints:chat1")
    await waitFor(() => expect(calls("/chats/chat1/attachments?")).toBe(2), later)
  })

  it("refetches on window focus, the fallback for what nothing pushes", async () => {
    panel()
    await waitFor(() => expect(calls("chat_id=chat1")).toBe(1))
    act(() => { window.dispatchEvent(new Event("focus")) })
    await waitFor(() => expect(calls("chat_id=chat1")).toBe(2), later)
  })
})

describe("the Shared with the crew strip stays current", () => {
  it("refetches after an attachment is stored in any chat", async () => {
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" />)
    expect(await screen.findByText("Plan.csv")).toBeInTheDocument()
    expect(calls("/shared-files?")).toBe(1)
    act(() => announceChatAttachments("chat9"))
    await waitFor(() => expect(calls("/shared-files?")).toBe(2), later)
  })
})
