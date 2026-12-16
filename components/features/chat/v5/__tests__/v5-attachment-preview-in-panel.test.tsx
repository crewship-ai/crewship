import { fireEvent, render, screen, within } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, fallback: T) => useState<T>(fallback) }
})
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => null }))
vi.mock("../panel/tabs/work-tab", () => ({ V5WorkTab: () => null }))
vi.mock("../panel/tabs/memory-tab", () => ({ V5MemoryTab: () => null }))
vi.mock("@/components/features/chat/artifact/xlsx-preview", () => ({ XlsxPreview: ({ path }: { path: string }) => <div data-testid="xlsx-preview">{path}</div> }))

import { V5RightPanel } from "../panel/v5-right-panel"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

beforeEach(() => {
  api.fetch.mockReset()
  api.fetch.mockImplementation((url: string) => {
    if (/\/chats\/chat1\/attachments\/at1\?/.test(url)) return Promise.resolve(new Response(new Uint8Array([80, 75, 3, 4])))
    if (url.includes("/chats/chat1/attachments?")) return json([{ id: "at1", filename: "Agent_1_strats.xlsx", size_bytes: 2048, created_at: "2026-12-16T09:14:00Z", storage: "blob", path: "" }])
    if (url.startsWith("/api/v1/agents/a1?")) return json({ crew_id: "c1", crew_name: "Operations", slug: "scout", name: "Scout" })
    if (url.includes("/shared-files?")) return json({ files: [] })
    if (url.includes("/chats?")) return json([])
    return json([])
  })
  Object.defineProperty(window, "innerWidth", { configurable: true, value: 1440 })
})

describe("a chat attachment clicked in Files", () => {
  it("opens its preview in the chat's panel and makes no artifact", async () => {
    render(<V5RightPanel sessionId="chat1" agentId="a1" agentName="Scout" crewName="Operations" executionProfile="trusted" open onOpenChange={vi.fn()} workspaceId="ws"
      activeTab="files" onTabChange={vi.fn()} openDocument={null} onCloseDocument={vi.fn()} onAddFileToMessage={vi.fn()} runActive={false} />)
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(await within(preview).findByTestId("xlsx-preview")).toHaveTextContent("Agent_1_strats.xlsx")
    expect(within(preview).getByRole("button", { name: /Open as Sheet in Artifacts/ })).toBeInTheDocument()
    const posts = api.fetch.mock.calls.filter(([u, init]) => String(u).includes("/document") || (init as RequestInit | undefined)?.method === "POST")
    expect(posts).toEqual([])
    fireEvent.click(within(preview).getByRole("button", { name: "Close preview" }))
    expect(screen.queryByTestId("chat-attachment-preview")).toBeNull()
  })
})
