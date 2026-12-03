import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { AgentMemoryTab, memoryEntries } from "../agent-memory-tab"
import { deleteMemoryEntry } from "../../v5/panel/tabs/memory-tab"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetch(...args) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ name: "Jamie", slug: "jamie", crewId: "crew-1" }) }))
vi.mock("../preferences-tab", () => ({ PreferencesTab: () => null }))
vi.mock("@/components/features/issues/markdown-content", () => ({ MarkdownContent: ({ children }: { children: string }) => <div>{children}</div> }))

let agentContent: string
beforeEach(() => {
  agentContent = "# Notes\n- Loan book lives in Finance / Lending\n- Numbers in CZK\n"
  apiFetch.mockReset()
  apiFetch.mockImplementation(async (url: string) => ({ ok: true, status: 200, json: async () => String(url).includes("/memory?")
    ? { documents: [
      { id: "agent:AGENT.md", name: "AGENT.md", scope: "agent", state: "available", content: agentContent, bytes: 60, revision: "rev-1" },
      { id: "crew:CREW.md", name: "CREW.md", scope: "crew", state: "available", content: "- Ship on Fridays\n", bytes: 20, revision: "rev-c" },
    ] }
    : { id: "agent-1", memory_enabled: true } }))
})

describe("memoryEntries", () => {
  it("splits bullets from the rest of a note", () => {
    expect(memoryEntries("# Notes\n- a\n* b \ntext")).toEqual({ entries: ["a", "b"], rest: "# Notes\ntext" })
  })

  it("accepts a tab after the marker and skips bullets inside fenced code", () => {
    expect(memoryEntries("-\tTabbed\n```\n- in code\n```\n~~~\n* also code\n~~~\n- after")).toEqual({
      entries: ["Tabbed", "after"], rest: "```\n- in code\n```\n~~~\n* also code\n~~~",
    })
  })
})

describe("AgentMemoryTab delete (P8)", () => {
  it("is read-only without onDeleteEntry", async () => {
    render(<AgentMemoryTab agentId="agent-1" workspaceId="ws-1" />)
    expect(await screen.findByText(/Loan book lives in Finance/)).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /Delete/ })).toBeNull()
  })

  it("asks before deleting, deletes the confirmed entry and reloads", async () => {
    const onDelete = vi.fn(async () => { agentContent = "# Notes\n- Numbers in CZK\n" })
    render(<AgentMemoryTab agentId="agent-1" workspaceId="ws-1" onDeleteEntry={onDelete} />)
    fireEvent.click(await screen.findByRole("button", { name: "Delete “Loan book lives in Finance / Lending”" }))
    expect(onDelete).not.toHaveBeenCalled()
    const confirm = screen.getByRole("group", { name: "Confirm delete" })
    expect(confirm).toHaveTextContent("Delete this from memory?")
    fireEvent.click(screen.getByRole("button", { name: "Delete" }))
    await waitFor(() => expect(onDelete).toHaveBeenCalledWith(expect.objectContaining({ name: "AGENT.md", revision: "rev-1" }), "Loan book lives in Finance / Lending"))
    await waitFor(() => expect(screen.queryByText("Loan book lives in Finance / Lending")).toBeNull())
    expect(screen.getByText("Numbers in CZK")).toBeInTheDocument()
    // Crew memory has its own delete.
    expect(screen.getByRole("button", { name: "Delete “Ship on Fridays”" })).toBeInTheDocument()
  })

  it("Cancel keeps the entry, and a refusal is shown", async () => {
    const onDelete = vi.fn(async () => { throw new Error("You don't have permission to change this agent's memory.") })
    render(<AgentMemoryTab agentId="agent-1" workspaceId="ws-1" onDeleteEntry={onDelete} />)
    fireEvent.click(await screen.findByRole("button", { name: "Delete “Numbers in CZK”" }))
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
    expect(onDelete).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Delete “Numbers in CZK”" }))
    fireEvent.click(screen.getByRole("button", { name: "Delete" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("You don't have permission")
    expect(screen.getByText("Numbers in CZK")).toBeInTheDocument()
  })

  it("reloads the notes after a refused delete too", async () => {
    const onDelete = vi.fn(async () => {
      agentContent = "# Notes\n- Numbers in CZK\n- Added meanwhile\n"
      throw new Error("The memory changed meanwhile. It has been reloaded; try again.")
    })
    render(<AgentMemoryTab agentId="agent-1" workspaceId="ws-1" onDeleteEntry={onDelete} />)
    fireEvent.click(await screen.findByRole("button", { name: "Delete “Numbers in CZK”" }))
    fireEvent.click(screen.getByRole("button", { name: "Delete" }))
    expect(await screen.findByText("Added meanwhile")).toBeInTheDocument()
  })
})

describe("deleteMemoryEntry", () => {
  it("sends the entry, its scope and the revision the panel read", async () => {
    apiFetch.mockResolvedValueOnce({ status: 200, json: async () => ({ scope: "crew", file: "CREW.md", entry: "Ship on Fridays", revision: 4, mutation_id: "m", idempotent: false }) })
    await deleteMemoryEntry({ agentId: "agent-1", workspaceId: "ws-1", doc: { scope: "crew", revision: "rev-c" }, entry: "Ship on Fridays", operationId: "op-1" })
    const [url, init] = apiFetch.mock.calls[0]
    expect(url).toBe("/api/v1/agents/agent-1/memory/entries?workspace_id=ws-1")
    expect(init.method).toBe("DELETE")
    expect(JSON.parse(init.body)).toEqual({ operation_id: "op-1", entry: "Ship on Fridays", scope: "crew", expected_sha256: "rev-c" })
  })

  it("turns a conflict into a sentence", async () => {
    apiFetch.mockResolvedValueOnce({ status: 409, json: async () => ({ code: "memory_conflict" }) })
    await expect(deleteMemoryEntry({ agentId: "a", workspaceId: "w", doc: { scope: "agent" }, entry: "x", operationId: "o" })).rejects.toThrow("The memory changed meanwhile")
  })
})
