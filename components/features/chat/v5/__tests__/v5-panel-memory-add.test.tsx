import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("../../right-panel-tabs/preferences-tab", () => ({ PreferencesTab: () => null }))

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("../panel/tabs/memory-list", () => ({ V5MemoryList: () => <div data-testid="agent-memory" /> }))

import { V5MemoryTab, memoryEntryError, statesCredential } from "../panel/tabs/memory-tab"

const respond = (body: unknown, status: number) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))
const stored = (entry: string, extra: Record<string, unknown> = {}) => ({ scope: "agent", file: "AGENT.md", entry, revision: 2, mutation_id: `m-${entry}`, idempotent: false, ...extra })

beforeEach(() => { api.fetch.mockReset() })

function type(value: string) {
  const input = screen.getByLabelText("Add to memory", { selector: "input" }) as HTMLInputElement
  fireEvent.change(input, { target: { value } })
  fireEvent.submit(input.closest("form")!)
  return input
}

describe("Memory tab Add (P8)", () => {
  it("posts on Enter and shows the entry only after the server stored it", async () => {
    let resolve!: (r: Response) => void
    api.fetch.mockImplementation(() => new Promise<Response>((r) => { resolve = r }))
    render(<V5MemoryTab agentId="a 1" workspaceId="ws" />)
    const input = type("  Loan book lives in Finance / Lending ")

    expect(api.fetch).toHaveBeenCalledTimes(1)
    const [url, init] = api.fetch.mock.calls[0]
    expect(url).toBe("/api/v1/agents/a%201/memory/entries?workspace_id=ws")
    expect(init.method).toBe("POST")
    const body = JSON.parse(init.body)
    expect(body.text).toBe("Loan book lives in Finance / Lending")
    expect(body.scope).toBe("agent")
    expect(body.operation_id).toMatch(/^panel-/)
    // Nothing optimistic before the 201.
    expect(screen.queryByRole("list", { name: "Added just now" })).toBeNull()
    expect(input.disabled).toBe(true)

    resolve(new Response(JSON.stringify(stored("Loan book lives in Finance / Lending")), { status: 201 }))
    expect(await screen.findByText("Loan book lives in Finance / Lending")).toBeTruthy()
    await waitFor(() => expect(input.value).toBe(""))
    expect(screen.getByTestId("agent-memory")).toBeTruthy()
  })

  it("shows a refusal inline, keeps the text, and retries with the same operation id", async () => {
    api.fetch.mockImplementationOnce(() => respond({ error: "forbidden" }, 403))
    render(<V5MemoryTab agentId="a1" workspaceId="ws" />)
    const input = type("Jana owns SME collections")

    expect((await screen.findByRole("alert")).textContent).toBe("You don't have permission to add to this agent's memory.")
    expect(input.value).toBe("Jana owns SME collections")
    expect(input.getAttribute("aria-invalid")).toBe("true")
    expect(screen.queryByRole("list", { name: "Added just now" })).toBeNull()

    api.fetch.mockImplementationOnce(() => respond(stored("Jana owns SME collections"), 201))
    fireEvent.submit(input.closest("form")!)
    expect(await screen.findByRole("list", { name: "Added just now" })).toBeTruthy()
    const first = JSON.parse(api.fetch.mock.calls[0][1].body).operation_id
    const second = JSON.parse(api.fetch.mock.calls[1][1].body).operation_id
    expect(second).toBe(first)
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("does not post an empty entry and has no form without a workspace", () => {
    const { unmount } = render(<V5MemoryTab agentId="a1" workspaceId="ws" />)
    type("   ")
    expect(api.fetch).not.toHaveBeenCalled()
    unmount()
    render(<V5MemoryTab agentId="a1" workspaceId={null} />)
    expect(screen.queryByLabelText("Add to memory", { selector: "input" })).toBeNull()
  })

  it("refuses a credential said in words, as the server does", () => {
    for (const text of ["my password is hunter2", "Password: hunter2", "the PIN is 1234", "pin code = 0000", "API key: sk-live-abc", "api_key=abc123", "access token is eyJhbGci", "secret is s3cr3t", "the passcode was 4321", "token: ghp_x"]) expect(statesCredential(text), text).toBe(true)
    for (const text of ["Prefers tables over prose", "The token is valid for a day", "Password rotation is monthly", "The secret is to start with the conclusion", "Pinned notes live in pins.md", "Ask before sharing a password", "Spin is the CFO's word for it"]) expect(statesCredential(text), text).toBe(false)
  })

  it("explains a secret, a full memory and a missing agent", () => {
    expect(memoryEntryError(422, { kind: "scrubber" })).toMatch(/password or key/)
    expect(memoryEntryError(422, { kind: "cap" })).toMatch(/full/)
    expect(memoryEntryError(404, null)).toMatch(/no longer available/)
    expect(memoryEntryError(500, null)).toMatch(/Try again/)
  })
})
