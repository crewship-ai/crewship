import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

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

let files: unknown[] = []
function server() {
  api.fetch.mockImplementation((url: string) => {
    if (url.includes("/chats/chat1/attachments?")) return json([])
    if (url.includes("/shared-files?")) return json({ files: [{ id: "f1", filename: "Plan.csv", content_type: "text/csv", size_bytes: 1, created_at: "2026-12-16T09:00:00Z" }] })
    if (url.includes("/files/activity")) return json([])
    if (url.includes("/chats?")) return json([], 200, { "X-Total-Count": "0" })
    if (url.includes("/chats/chat1/files?")) return json({ files, truncated: false })
    if (url.includes("/runs?")) return json([])
    if (url.includes("subdir=scout")) return json([], 200, { "X-Crewship-Folder-Actions": "read,write" })
    return json([])
  })
}
const panel = () => render(<CrewFilesPanel workspaceId="ws" crewId="c1" agentSlug="scout" agentName="Scout" agentId="a1" chatId="chat1" />)

beforeEach(() => { api.fetch.mockReset(); rt.listeners.clear(); rt.channels.length = 0; files = []; server() })

describe("the chat Files panel stays current", () => {
  it("listens on the crew channel for the agent's file writes", async () => {
    panel()
    await waitFor(() => expect(rt.channels).toContain("crew:c1"))
  })

  it("shows a file the agent made when its run completes", async () => {
    panel()
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(1))
    files = [{ id: "f1", path: "c1/scout/runs/run1/out.csv", rel_path: "out.csv", name: "out.csv", size: 1, place: "runs", actions: ["read"], versions: [] }]
    emit("run.completed", { run_id: "run1", agent_id: "a1", status: "COMPLETED" })
    expect(await screen.findByText("out.csv", {}, later)).toBeInTheDocument()
  })

  it("keeps the previous list and queues only one more refresh during a slow listing", async () => {
    const output = (name: string) => ({ id: name, path: `c1/scout/runs/run1/${name}`, rel_path: name, name, size: 1, place: "runs", actions: ["read"], versions: [] })
    files = [output("original.csv")]
    panel()
    await screen.findByText("original.csv")
    const respond = api.fetch.getMockImplementation()!
    const pending = Promise.withResolvers<Response>()
    const trailing = Promise.withResolvers<Response>()
    let requests = 0
    api.fetch.mockImplementation((url: string) => {
      if (url.includes("/chats/chat1/files?")) return ++requests === 1 ? pending.promise : trailing.promise
      return respond(url)
    })
    vi.useFakeTimers()
    try {
      const burst = async (event: string) => {
        emit(event, { run_id: "run1", agent: "scout", agent_id: "a1" })
        await act(async () => { await vi.advanceTimersByTimeAsync(600) })
      }
      await burst("run.started")
      await burst("file.event")
      await burst("file.event")
      await burst("run.completed")
      expect(requests).toBe(1)
      expect(screen.getByText("original.csv")).toBeInTheDocument()
      expect(screen.queryByText("Loading…")).not.toBeInTheDocument()
      files = [output("final.csv")]
      await act(async () => {
        pending.resolve(await json({ files: [output("progress.csv")], truncated: false }))
        await vi.advanceTimersByTimeAsync(0)
      })
      expect(requests).toBe(2)
      expect(screen.getByText("progress.csv")).toBeInTheDocument()
      await act(async () => {
        trailing.resolve(await json({ files, truncated: false }))
        await vi.advanceTimersByTimeAsync(0)
      })
      expect(screen.getByText("final.csv")).toBeInTheDocument()
    } finally {
      vi.useRealTimers()
    }
  })

  it("ignores a hidden listing that arrives after hidden files were turned off", async () => {
    panel()
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(1))
    const respond = api.fetch.getMockImplementation()!
    const pending = Promise.withResolvers<Response>()
    const trailing = Promise.withResolvers<Response>()
    api.fetch.mockImplementation((url: string) => {
      if (!url.includes("/chats/chat1/files?")) return respond(url)
      return url.includes("hidden=true") ? pending.promise : trailing.promise
    })
    for (const name of ["Show hidden files", "Hide hidden files"]) {
      fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
      fireEvent.click(screen.getByRole("menuitem", { name }))
    }
    const hidden = { id: "h", path: "c1/scout/runs/run1/.secret", rel_path: ".secret", name: ".secret", size: 1, place: "runs", actions: ["read"], versions: [] }
    await act(async () => { pending.resolve(await json({ files: [hidden] })) })
    expect(calls("/chats/chat1/files?")).toBe(3)
    expect(screen.queryByText(".secret")).not.toBeInTheDocument()
    await act(async () => { trailing.resolve(await json({ files: [] })) })
  })

  it.each([0, 502])("keeps the previous file list on transient failure %i and shows the error", async status => {
    files = [{ id: "f1", path: "c1/scout/runs/run1/report.csv", rel_path: "report.csv", name: "report.csv", size: 1, place: "runs", actions: ["read"], versions: [] }]
    panel()
    await screen.findByText("report.csv")
    const respond = api.fetch.getMockImplementation()!
    api.fetch.mockImplementation((url: string) => {
      if (!url.includes("/chats/chat1/files?")) return respond(url)
      return status ? json({ error: "Gateway failed" }, status) : Promise.reject(new TypeError("Offline"))
    })
    emit("run.completed", { run_id: "run1", agent_id: "a1" })
    await screen.findByText(/Files couldn’t be listed/, {}, later)
    expect(screen.getByText("report.csv")).toBeInTheDocument()
    server()
    emit("run.started", { run_id: "run2", agent_id: "a1" })
    await waitFor(() => expect(screen.queryByText(/Files couldn’t be listed/)).not.toBeInTheDocument(), later)
  })

  it.each([401, 403, 404])("drops cached file names on access failure %i", async status => {
    files = [{ id: "f1", path: "c1/scout/runs/run1/report.csv", rel_path: "report.csv", name: "report.csv", size: 1, place: "runs", actions: ["read"], versions: [] }]
    panel()
    expect(await screen.findByText("report.csv")).toBeInTheDocument()
    api.fetch.mockImplementation(() => json({ error: "Chat not found" }, status))
    emit("run.completed", { run_id: "run1", agent_id: "a1", status: "COMPLETED" })
    await waitFor(() => expect(screen.queryByText("report.csv")).not.toBeInTheDocument(), later)
    expect(screen.getByText(/Files couldn’t be listed/)).toBeInTheDocument()
  })

  it("refetches files and attachments once per burst of this agent's events, and ignores other agents", async () => {
    panel()
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(1))
    const attachments = calls("/chats/chat1/attachments?")
    emit("run.started", { run_id: "x", agent_id: "other" })
    emit("file.event", { agent: "someone", path: "someone/a.txt" })
    emit("run.started", { run_id: "run2", agent_id: "a1" })
    emit("file.event", { agent: "scout", path: "scout/runs/run2/out.csv" })
    emit("run.failed", { run_id: "run2", agent_id: "a1" })
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(2), later)
    expect(calls("/chats/chat1/attachments?")).toBe(attachments + 1)
    await new Promise(r => setTimeout(r, 700))
    expect(calls("/chats/chat1/files?")).toBe(2)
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
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(1))
    act(() => { window.dispatchEvent(new Event("focus")) })
    await waitFor(() => expect(calls("/chats/chat1/files?")).toBe(2), later)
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

it("checks a lost copy reply in the panel before another click can create a second file", async () => {
  files = [{ id: "f1", path: "c1/scout/runs/run1/report.csv", rel_path: "report.csv", name: "report.csv", size: 1, place: "runs", actions: ["read"], versions: [] }]
  const original = api.fetch.getMockImplementation()!
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (url.includes("/files/move?")) return json({}, calls("/files/move?") === 1 ? 502 : 409)
    if (url.includes("/download?")) return new Response("x")
    if (url.includes("subdir=scout") && calls("/files/move?")) {
      return json([{ path: "c1/scout/report.csv", name: "report.csv", size: 1, actions: ["read"] }])
    }
    return original(url, init)
  })
  panel()
  const copy = async () => {
    const source = '[data-path="c1/scout/runs/run1/report.csv"]'
    await waitFor(() => expect(document.querySelector(source)).toBeTruthy())
    fireEvent.contextMenu(document.querySelector(source)!)
    fireEvent.click(screen.getByRole("menuitem", { name: "Copy to Scout’s home" }))
  }
  await copy()
  expect(await screen.findByText(/report.csv is copied/)).toBeTruthy()
  await copy()
  await waitFor(() => expect(calls("/download?")).toBe(4))
  expect(calls("/files/move?")).toBe(1)
})
