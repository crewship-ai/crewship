import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: (...args: unknown[]) => apiFetch(...args) }))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: "u1" } } }) }))
const prefs = vi.hoisted(() => ({
  change: vi.fn(),
  setConsent: vi.fn(),
  optedOut: false,
}))
vi.mock("@/hooks/use-feedback-preferences", () => ({
  useAgentPreferences: () => ({
    entries: { isPending: false, data: [{ id: "e1", revision: 1, reason: "Next time, keep answers concise.", value: "", status: "saved" }] },
    consent: { data: { opted_out: prefs.optedOut } },
    change: { mutateAsync: prefs.change },
    setConsent: { mutateAsync: prefs.setConsent, isPending: false },
  }),
}))

import { noteLines, V5AboutYou } from "../panel/tabs/about-you"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status }))

beforeEach(() => {
  prefs.change.mockReset().mockResolvedValue(undefined)
  prefs.setConsent.mockReset().mockResolvedValue(undefined)
  prefs.optedOut = false
  apiFetch.mockReset()
  apiFetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "DELETE") return json({}, 200)
    if (url.includes("/user-model")) return json({ exists: true, facts: [{ key: "language", value: "Czech" }] })
    if (url.includes("/peer-cards")) return json({ peers: [{ id: "c1", agent_slug: "sam", content: "# Working with Pavel\n- Prefers tables over prose\n" }, { id: "c2", agent_slug: "other", content: "- Not Sam's" }] })
    return json({})
  })
})

describe("About you (P8)", () => {
  it("folds preferences, profile facts and this agent's notes into one group, with the personal-memory switch as its footer", async () => {
    render(<V5AboutYou agentId="a1" workspaceId="ws" agentName="Sam" agentSlug="sam" query="" />)
    const group = screen.getByRole("region", { name: "About you" })
    expect(within(group).getByRole("button", { name: /About you/ }).getAttribute("aria-expanded")).toBe("true")
    expect(within(group).getByText("Next time, keep answers concise.")).toBeTruthy()
    expect(await within(group).findByText(/: Czech$/)).toBeTruthy()
    expect(await within(group).findByText("Prefers tables over prose")).toBeTruthy()
    expect(within(group).queryByText("Not Sam's")).toBeNull()
    expect(within(group).queryByRole("button", { name: "Delete “Prefers tables over prose”" })).toBeNull()
    expect(screen.getByTestId("v5-personal-memory").textContent).toBe("Personal memory on·Turn off and forget")
  })

  it("forgets a preference and a profile fact after a confirm", async () => {
    render(<V5AboutYou agentId="a1" workspaceId="ws" agentName="Sam" agentSlug="sam" query="" />)
    fireEvent.click(screen.getByRole("button", { name: "Delete “Next time, keep answers concise.”" }))
    fireEvent.click(within(screen.getByRole("group", { name: "Confirm delete" })).getByRole("button", { name: "Delete" }))
    await waitFor(() => expect(prefs.change).toHaveBeenCalledWith({ entry: expect.objectContaining({ id: "e1" }) }))
    const fact = await screen.findByText(/: Czech$/)
    fireEvent.click(screen.getByRole("button", { name: `Delete “${fact.textContent}”` }))
    fireEvent.click(within(screen.getByRole("group", { name: "Confirm delete" })).getByRole("button", { name: "Delete" }))
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith("/api/v1/users/me/user-model/facts/language?workspace_id=ws", { method: "DELETE" }))
  })

  it("turns personal memory off only after the confirm dialog", async () => {
    render(<V5AboutYou agentId="a1" workspaceId="ws" agentName="Sam" agentSlug="sam" query="" />)
    fireEvent.click(screen.getByRole("button", { name: "Turn off and forget" }))
    expect(prefs.setConsent).not.toHaveBeenCalled()
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Turn off and forget" }))
    await waitFor(() => expect(prefs.setConsent).toHaveBeenCalledWith(true))
  })

  it("note lines drop headings and markdown", () => {
    expect(noteLines("# Title\n- **Bold** point\n\ntext")).toEqual(["Bold point", "text"])
  })
})
