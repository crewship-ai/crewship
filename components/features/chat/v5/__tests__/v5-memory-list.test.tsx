import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import type { MemoryDocument } from "@/components/features/crews/memory-notes-browser"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetch(...args) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ name: "Sam", slug: "sam", crewId: "crew-1" }) }))
vi.mock("../panel/tabs/about-you", () => ({ V5AboutYou: ({ refresh }: { refresh?: number }) => <section aria-label="About you" data-refresh={refresh} /> }))

import { memoryModel, plainMemoryText, V5MemoryList } from "../panel/tabs/memory-list"

const doc = (name: string, content: string, scope = "agent"): MemoryDocument => ({ id: `${scope}:${name}`, name, scope, state: "available", content, bytes: content.length, revision: `rev-${name}` })
const day = (date: string, lines: string[]) => doc(`daily/${date}.md`, `# ${date}\n${lines.map((l) => `- ${l}`).join("\n")}\n`)

let documents: MemoryDocument[]
beforeEach(() => {
  documents = [
    doc("AGENT.md", "# AGENT.md — sam\n## Facts\n- Loan book lives in **Finance / Lending**\n- Numbers in CZK\n"),
    doc("pins.md", "# Pinned\n- Always cite the source sheet\n"),
    day("2026-12-01", ["Read the loan book"]),
    day("2026-12-02", ["Asked who calls SME loans", "Ranked by balance"]),
    day("2026-11-30", ["Older day"]),
    day("2026-11-29", ["Oldest day"]),
    doc("CREW.md", "- Ship on Fridays\n", "crew"),
  ]
  apiFetch.mockReset()
  apiFetch.mockImplementation(async (url: string) => ({ ok: true, status: 200, json: async () => String(url).includes("/memory?") ? { documents } : { id: "a1", memory_enabled: true } }))
})

describe("memory model (P8 for scale)", () => {
  it("groups in plain language, entries as lines without headings, days newest first", () => {
    const model = memoryModel(documents)
    expect(model.about.map((i) => i.text)).toEqual(["Loan book lives in Finance / Lending", "Numbers in CZK"])
    expect(model.about.every((i) => i.deletable)).toBe(true)
    expect(model.pinned.map((i) => i.text)).toEqual(["Always cite the source sheet"])
    expect(model.pinned[0].deletable).toBe(false)
    expect(model.days.map((d) => d.doc.name)).toEqual(["daily/2026-12-02.md", "daily/2026-12-01.md", "daily/2026-11-30.md", "daily/2026-11-29.md"])
    expect(model.crew.map((i) => i.text)).toEqual(["Ship on Fridays"])
    expect(model.total).toBe(9)
  })

  it("strips markdown to one calm line", () => {
    expect(plainMemoryText("See [the sheet](https://x) and `code` **now**")).toBe("See the sheet and code now")
  })
})

describe("V5MemoryList", () => {
  it("shows groups with counts, no file-name headings, and the journal collapsed to three days", async () => {
    render(<V5MemoryList agentId="a1" workspaceId="ws" />)
    const about = await screen.findByRole("region", { name: "About Sam" })
    expect(within(about).getByText("Numbers in CZK")).toBeTruthy()
    expect(screen.queryByText(/AGENT\.md — sam/)).toBeNull()
    expect(screen.queryByRole("heading")).toBeNull()
    const days = screen.getByRole("region", { name: "Recent days" })
    const toggle = within(days).getByRole("button", { name: /Recent days/ })
    expect(toggle.getAttribute("aria-expanded")).toBe("false")
    expect(toggle.textContent).toContain("5")
    fireEvent.click(toggle)
    expect(within(days).getAllByRole("button", { expanded: false }).length).toBe(3)
    fireEvent.click(within(days).getByRole("button", { name: "Show older (1)" }))
    expect(within(days).getAllByRole("button", { expanded: false }).length).toBe(4)
    expect(screen.getByRole("region", { name: "Shared with the crew" })).toBeTruthy()
    expect(screen.queryByRole("region", { name: "Your preferences" })).toBeNull()
    expect(screen.getByRole("region", { name: "About you" })).toBeTruthy()
  })

  it("an entry expands to show where it is kept; Delete confirms first", async () => {
    const onDeleteEntry = vi.fn().mockResolvedValue(undefined)
    render(<V5MemoryList agentId="a1" workspaceId="ws" onDeleteEntry={onDeleteEntry} />)
    fireEvent.click(await screen.findByRole("button", { name: "Numbers in CZK" }))
    expect(screen.getByText("Agent knowledge · AGENT.md")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Delete “Numbers in CZK”" }))
    expect(onDeleteEntry).not.toHaveBeenCalled()
    fireEvent.click(within(screen.getByRole("group", { name: "Confirm delete" })).getByRole("button", { name: "Delete" }))
    await waitFor(() => expect(onDeleteEntry).toHaveBeenCalledWith(expect.objectContaining({ name: "AGENT.md" }), "Numbers in CZK"))
  })

  it("offers a filter past ten entries that opens the groups it matches in", async () => {
    documents.push(doc("lessons.md", "- Check the cut-off date\n- Round to whole CZK\n"))
    render(<V5MemoryList agentId="a1" workspaceId="ws" />)
    fireEvent.change(await screen.findByRole("searchbox", { name: "Filter memory" }), { target: { value: "sme" } })
    expect(screen.getByText("Asked who calls SME loans")).toBeTruthy()
    expect(screen.queryByText("Numbers in CZK")).toBeNull()
  })

  it("a save or Undo from the chat reads memory and About you again", async () => {
    const { rerender } = render(<V5MemoryList agentId="a1" workspaceId="ws" refreshKey="0" />)
    await screen.findByRole("region", { name: "About Sam" })
    const reads = () => apiFetch.mock.calls.filter(([url]) => String(url).includes("/memory?")).length
    const before = reads()
    expect(screen.getByRole("region", { name: "About you" })).toHaveAttribute("data-refresh", "0")
    rerender(<V5MemoryList agentId="a1" workspaceId="ws" refreshKey="1" />)
    await waitFor(() => expect(reads()).toBeGreaterThan(before))
    expect(screen.getByRole("region", { name: "About you" })).toHaveAttribute("data-refresh", "1")
  })
})
