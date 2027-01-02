import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { fireEvent, render, screen } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { AgentCard } from "@/lib/chat-v5-api"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async (orig) => ({ ...(await orig<typeof import("@/lib/api-fetch")>()), apiFetch: api.fetch }))

import { V5AgentCard, V5AgentCardLive } from "../thread/v5-agent-card"

const agent = { id: "a1", name: "Ledger", slug: "ledger", status: "IDLE", llm_model: "claude-sonnet-4-5", cli_adapter: "CLAUDE_CODE", crew: { name: "Finance", slug: "finance", color: null } }
const recent = new Date(Date.now() - 2 * 3600_000).toISOString()
const card = (extra: Partial<AgentCard> = {}): AgentCard => ({
  agent_id: "a1", adapter: "CLAUDE_CODE", provider: "anthropic", model: "claude-sonnet-4-5",
  runtime_version: "2.1.30", runtime_version_at: recent, tool_profile: "CODING",
  tools: [{ name: "github", display_name: "GitHub", scope: "crew" }, { name: "linear", display_name: "", scope: "workspace" }],
  memory: { state: "available", count: 12, last_updated_at: recent },
  skills: [{ name: "q3", display_name: "Quarter close", slug: "q3", enabled: true }, { name: "old", display_name: "Old report", slug: "old", enabled: false }],
  ...extra,
})
const live = () => render(<QueryClientProvider client={new QueryClient()}><V5AgentCardLive agent={agent as never} /></QueryClientProvider>)

beforeEach(() => api.fetch.mockReset())

describe("V3 agent card from the server", () => {
  it("loading: says so under the roster rows, then shows the details", async () => {
    let resolve!: (r: Response) => void
    api.fetch.mockReturnValueOnce(new Promise<Response>((r) => { resolve = r }))
    live()
    expect(screen.getByRole("status")).toHaveTextContent("Loading details…")
    expect(screen.getByText("Model")).toBeInTheDocument()
    resolve(new Response(JSON.stringify(card()), { status: 200 }))
    expect(await screen.findByText("Claude Code 2.1.30")).toBeInTheDocument()
    expect(api.fetch).toHaveBeenCalledWith("/api/v1/agents/a1/card")
    expect(screen.queryByRole("status")).toBeNull()
  })

  it("ready: version, access, tools, enabled skills and memory with its age", () => {
    const onMemory = vi.fn()
    render(<V5AgentCard agent={agent as never} details={{ state: "ready", card: card() }} onOpenMemory={onMemory} />)
    expect(screen.getByText("Claude Code 2.1.30")).toHaveAttribute("title", "Reported by the last run, 2h ago")
    expect(screen.getByText("Coding tools")).toBeInTheDocument()
    expect(screen.getByText("GitHub")).toHaveAttribute("title", "Set up for the crew")
    expect(screen.getByText("linear")).toBeInTheDocument()
    expect(screen.getByText("Quarter close")).toBeInTheDocument()
    expect(screen.queryByText("Old report")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "12 things Ledger remembers · updated 2h ago" }))
    expect(onMemory).toHaveBeenCalledOnce()
  })

  it("no reported version: the runtime shows without one, never 'unknown'", () => {
    render(<V5AgentCard agent={agent as never} details={{ state: "ready", card: card({ runtime_version: null, runtime_version_at: null, tool_profile: null }) }} />)
    expect(screen.getByText("Claude Code")).toBeInTheDocument()
    expect(screen.queryByText(/unknown/i)).toBeNull()
    expect(screen.queryByText("Access")).toBeNull()
  })

  it("empty: no tools row, skills say none, memory says nothing yet", () => {
    render(<V5AgentCard agent={agent as never} onOpenMemory={vi.fn()} details={{ state: "ready", card: card({ tools: [], skills: [], memory: { state: "empty", count: 0, last_updated_at: null } }) }} />)
    expect(screen.queryByText("Tools")).toBeNull()
    expect(screen.getByText("None")).toBeInTheDocument()
    expect(screen.getByText("Nothing remembered yet")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /remember/ })).toBeNull()
  })

  it("unavailable memory and skills all turned off", () => {
    render(<V5AgentCard agent={agent as never} details={{ state: "ready", card: card({ skills: [{ name: "x", display_name: "X", slug: "x", enabled: false }], memory: { state: "unavailable", count: 0, last_updated_at: null } }) }} />)
    expect(screen.getByText("Memory can't be read right now")).toBeInTheDocument()
    expect(screen.getByText("None turned on")).toBeInTheDocument()
  })

  it("error: keeps the roster rows and says the rest could not be loaded", async () => {
    api.fetch.mockResolvedValueOnce(new Response("{}", { status: 404 }))
    live()
    expect(await screen.findByText("More details could not be loaded.")).toBeInTheDocument()
    expect(screen.getByText("Model")).toBeInTheDocument()
    expect(screen.getByRole("link", { name: "Open in Crews" })).toBeInTheDocument()
  })
})
