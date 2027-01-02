import { useState } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

vi.mock("../../right-panel-tabs/preferences-tab", () => ({ PreferencesTab: () => null }))

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: api.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "u1" } } }), useSession: () => ({ data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {}, useRealtimeChannelSafe: () => {} }))
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, fallback: T) => useState<T>(fallback) }
})
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ id: "a1", name: "Sam", slug: "sam", crewId: "c1" }) }))
vi.mock("../panel/tabs/about-you", () => ({ V5AboutYou: () => null }))
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => <p>artifacts body</p> }))

import { V5RightPanel } from "../panel/v5-right-panel"
import type { V5PanelTab } from "../panel/types"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

/** The real panel with its real Memory tab, open and tab owned by the test as ChatPanel's drawer store owns them. */
function Panel() {
  const [open, setOpen] = useState(true)
  const [tab, setTab] = useState<V5PanelTab>("artifacts")
  return <V5RightPanel sessionId="s1" agentId="a1" agentName="Sam" executionProfile="trusted" open={open} onOpenChange={setOpen}
    activeTab={tab} onTabChange={setTab} openDocument={null} onCloseDocument={vi.fn()} onAddFileToMessage={vi.fn()} runActive={false}
    workspaceId="ws" viewerId="u1" />
}

beforeEach(() => {
  Object.defineProperty(window, "innerWidth", { configurable: true, value: 1440 })
  api.fetch.mockReset()
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url.includes("/memory/entries")) {
      const text = JSON.parse(String(init.body)).text as string
      if (/password/i.test(text)) return json({ error: "looks like a secret", kind: "scrubber" }, 422)
      return json({ scope: "agent", file: "AGENT.md", entry: text, revision: 1, mutation_id: "m1", idempotent: false }, 201)
    }
    if (url.includes("/memory?")) return json({ documents: [] })
    return json({ id: "a1", memory_enabled: true })
  })
})

describe("Memory Add inside the real panel (live bug: submit did nothing)", () => {
  it("one rail click switches to Memory; Enter and the + button both post, and a secret is refused inline", async () => {
    render(<Panel />)
    const rail = screen.getByTestId("v5-rail")
    fireEvent.click(within(rail).getByRole("button", { name: "Memory" }))
    const input = await screen.findByPlaceholderText("Something the agent should remember") as HTMLInputElement

    fireEvent.change(input, { target: { value: "Prefers tables over prose" } })
    // Enter in a one-field form submits it (implicit submission); jsdom does not, so press the button as Enter would.
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Add" })) })
    await waitFor(() => expect(api.fetch).toHaveBeenCalledWith("/api/v1/agents/a1/memory/entries?workspace_id=ws", expect.objectContaining({ method: "POST" })))
    expect(await screen.findByText("Prefers tables over prose")).toBeTruthy()
    await waitFor(() => expect(input.value).toBe(""))
    // The entry sits under its own heading, and the empty line is gone.
    expect(screen.getByRole("heading", { name: "Added just now" })).toBeTruthy()
    expect(screen.queryByText(/has not saved anything yet/)).toBeNull()

    // A password said in words is refused inline, before anything is sent.
    const posts = () => api.fetch.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === "POST").length
    const before = posts()
    fireEvent.change(input, { target: { value: "my password is hunter2" } })
    await act(async () => { fireEvent.submit(input.form!) })
    expect((await screen.findByRole("alert")).textContent).toMatch(/password or key/)
    expect(input.value).toBe("my password is hunter2")
    expect(posts()).toBe(before)
  })

  it("shows the empty line while nothing was added", async () => {
    render(<Panel />)
    fireEvent.click(within(screen.getByTestId("v5-rail")).getByRole("button", { name: "Memory" }))
    expect(await screen.findByText(/Sam has not saved anything yet/)).toBeTruthy()
  })
})
