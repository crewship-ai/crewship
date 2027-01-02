import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, within } from "@testing-library/react"

import { SecretSettings, settingsExpected, type SettingsCredential } from "../secret-settings"

const h = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher }))
vi.mock("../brand-picker", () => ({
  BrandPicker: ({ value, onChange }: { value: string; onChange: (v: string) => void }) => <input aria-label="Service" value={value} onChange={(e) => onChange(e.target.value)} />,
}))

const secret: SettingsCredential = {
  id: "c1", name: "Deploy key", description: "Old", type: "USERPASS", provider: "NONE", scope: "WORKSPACE",
  tags: ["ops"], token_expires_at: "2026-12-30T08:00:00Z", username: "bot", created_at: "2026-01-01T00:00:00Z", agent_names: [],
}
const refresh = vi.fn()
const ui = (over: Partial<SettingsCredential> = {}) => (
  <SecretSettings workspaceId="ws" credential={{ ...secret, ...over }} isLogin={false} canUpdate canDelete={false}
    crewsById={{}} knownTags={[]} fields={[]} onRefresh={refresh} onDeleted={vi.fn()} dependents={null} />
)
const show = () => render(ui())
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
const save = () => act(async () => {
  fireEvent.click(within(screen.getByRole("region", { name: "Unsaved changes" })).getByRole("button", { name: "Save" }))
})
const sent = (n: number) => JSON.parse(String(h.fetcher.mock.calls[n][1].body))
const reply = (status: number, body: unknown) => {
  const res = { ok: status < 400, status, json: async () => body, clone: () => res }
  return res
}
const conflict = (current: Record<string, unknown>) => reply(409, { error: "changed", code: "changed_elsewhere", current })

beforeEach(() => {
  h.fetcher.mockReset()
  h.fetcher.mockResolvedValue(reply(200, {}))
  refresh.mockReset()
})

describe("a secret changed elsewhere right before the save", () => {
  it.each([
    ["Name", "name", "Mine", "Deploy key", "Theirs", "Theirs", "Theirs"],
    ["Description", "description", "Mine", "Old", "Theirs", "Theirs", "Theirs"],
    ["Service", "provider", "SLACK", "NONE", "GITLAB", "GITLAB", "GITLAB"],
    ["Username", "username", "mine", "bot", "theirs", "theirs", "theirs"],
    ["Expires", "token_expires_at", "2027-01-15", "2026-12-30", "2027-03-01T10:00:00Z", "2027-03-01", "2027-03-01"],
  ])("%s: keeps the text, says what it is now, and replaces it only on the next save", async (label, field, mine, from, current, shown, next) => {
    h.fetcher.mockResolvedValueOnce(conflict({ [field]: current }))
    show()
    type(label, mine)
    await save()
    expect(sent(0).expected).toEqual({ [field]: from })
    expect(screen.getByText(`Changed elsewhere to “${shown}”. Save to replace it.`)).toBeInTheDocument()
    expect(screen.getByLabelText(label)).toHaveValue(mine)
    expect(refresh).toHaveBeenCalled()
    await save()
    expect(sent(1).expected).toEqual({ [field]: next })
    expect(sent(1)[field]).toBe(sent(0)[field])
    expect(screen.queryByText(/Changed elsewhere to/)).toBeNull()
  })

  it("adds the typed tag to somebody else's tags", async () => {
    h.fetcher.mockResolvedValueOnce(conflict({ tags: ["ops", "theirs"] }))
    show()
    type("Tags", "mine")
    await save()
    await save()
    expect(sent(1)).toEqual({ tags: ["ops", "theirs", "mine"], expected: { tags: ["ops", "theirs"] } })
  })

  const seven = ["t1", "t2", "t3", "t4", "t5", "t6", "t7"]
  const over = "Remove 1 tag to save. A secret can have up to 8."
  const saveButton = () => within(screen.getByRole("region", { name: "Unsaved changes" })).getByRole("button", { name: "Save" })

  it.each([["still in the field", false], ["added", true]])("keeps all nine tags when both people added the eighth (%s), and saves after one is removed", async (_, added) => {
    h.fetcher.mockResolvedValueOnce(conflict({ tags: [...seven, "theirs"] }))
    render(ui({ tags: seven }))
    type("Tags", "mine")
    if (added) fireEvent.click(screen.getByRole("button", { name: "Add tag" }))
    await save()
    expect(screen.getByText(over)).toBeInTheDocument()
    expect(saveButton()).toBeDisabled()
    for (const t of [...seven, "theirs"]) expect(screen.getByText(t)).toBeInTheDocument()
    if (added) expect(screen.getByText("mine")).toBeInTheDocument()
    else expect(screen.getByLabelText("Tags")).toHaveValue("mine")
    fireEvent.click(screen.getByRole("button", { name: "Remove tag t1" }))
    expect(screen.queryByText(over)).toBeNull()
    await save()
    expect(sent(1)).toEqual({ tags: [...seven.slice(1), "theirs", "mine"], expected: { tags: [...seven, "theirs"] } })
  })

  it("keeps all nine tags after a refresh too", () => {
    const view = render(ui({ tags: seven }))
    type("Tags", "mine")
    fireEvent.click(screen.getByRole("button", { name: "Add tag" }))
    view.rerender(ui({ tags: [...seven, "theirs"] }))
    for (const t of [...seven, "theirs", "mine"]) expect(screen.getByText(t)).toBeInTheDocument()
    expect(screen.getByText(over)).toBeInTheDocument()
    expect(saveButton()).toBeDisabled()
  })

  it("does not clear a tag that is too long, and says why it cannot be saved", () => {
    show()
    type("Tags", "x".repeat(33))
    fireEvent.click(screen.getByRole("button", { name: "Add tag" }))
    expect(screen.getByLabelText("Tags")).toHaveValue("x".repeat(33))
    expect(screen.getByText(/A tag can have up to 32 characters/)).toBeInTheDocument()
    expect(saveButton()).toBeDisabled()
    type("Tags", "ž".repeat(32))
    expect(saveButton()).toBeEnabled()
  })

  it("does not take its own trimmed name for somebody else's", async () => {
    show()
    type("Name", "Mine ")
    await save()
    type("Name", "Mine too")
    await save()
    expect(sent(1)).toEqual({ name: "Mine too", expected: { name: "Mine" } })
  })

  it("names only the fields it changes", () => {
    const base = { name: "n", description: "", provider: "p", tags: [], expires: "", username: "", scope: "WORKSPACE" as const, crewIds: [] }
    expect(settingsExpected({ token_expires_at: "x", scope: "CREW", crew_ids: ["a"] }, base)).toEqual({ token_expires_at: null, scope: "WORKSPACE", crew_ids: [] })
  })
})

describe("a secret refreshed with somebody else's change while it is being edited", () => {
  it.each([
    ["Name", "name", "Mine", "Theirs", "Theirs"],
    ["Description", "description", "Mine", "Theirs", "Theirs"],
    ["Service", "provider", "SLACK", "GITLAB", "GITLAB"],
    ["Username", "username", "mine", "theirs", "theirs"],
    ["Expires", "token_expires_at", "2027-01-15", "2027-03-01T10:00:00Z", "2027-03-01"],
  ])("%s: says so at once, and the first save replaces it", async (label, field, mine, theirs, shown) => {
    const view = show()
    type(label, mine)
    view.rerender(ui({ [field]: theirs }))
    expect(screen.getByText(`Changed elsewhere to “${shown}”. Save to replace it.`)).toBeInTheDocument()
    expect(screen.getByLabelText(label)).toHaveValue(mine)
    await save()
    expect(sent(0).expected).toEqual({ [field]: shown })
    expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
  })

  it.each([
    ["Name", "name", "Deploy key"],
    ["Description", "description", "Old"],
    ["Username", "username", "bot"],
  ])("%s: an added space is an edit too", (label, field, value) => {
    const view = show()
    type(label, `${value} `)
    view.rerender(ui({ [field]: "Theirs" }))
    expect(screen.getByLabelText(label)).toHaveValue(`${value} `)
    expect(screen.getByText("Changed elsewhere to “Theirs”. Save to replace it.")).toBeInTheDocument()
  })

  it("says so before sharing with the workspace drops crews somebody else picked", async () => {
    const view = render(ui({ scope: "CREW", crew_ids: ["a"] }))
    fireEvent.click(screen.getByRole("radio", { name: "Workspace" }))
    view.rerender(ui({ scope: "CREW", crew_ids: ["a", "b"] }))
    expect(screen.getByText("The selected crews changed elsewhere. Save to replace them.")).toBeInTheDocument()
    await save()
    expect(sent(0)).toEqual({ scope: "WORKSPACE", crew_ids: [], expected: { scope: "CREW", crew_ids: ["a", "b"] } })
    expect(screen.queryByText(/changed elsewhere/)).toBeNull()
  })

  it("takes the notice away when the other value is typed in", () => {
    const view = show()
    type("Name", "Mine")
    view.rerender(ui({ name: "Theirs" }))
    type("Name", "Theirs")
    expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
  })

  it("merges tags without a notice", () => {
    const view = show()
    fireEvent.click(screen.getByLabelText("Remove tag ops"))
    view.rerender(ui({ tags: ["ops", "theirs"] }))
    expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
  })

  it.each(["before", "after"])("does not call its own saved name somebody else's when it lands %s the answer", async (when) => {
    let answer!: (v: unknown) => void
    h.fetcher.mockReturnValueOnce(new Promise((resolve) => { answer = resolve }))
    const view = show()
    type("Name", "Mine ")
    await save()
    type("Name", "Mine and more")
    if (when === "before") view.rerender(ui({ name: "Mine" }))
    await act(async () => answer(reply(200, {})))
    if (when === "after") view.rerender(ui({ name: "Mine" }))
    expect(screen.getByLabelText("Name")).toHaveValue("Mine and more")
    expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
  })

  it.each([
    ["refused", () => Promise.resolve(reply(403, { error: "Forbidden" })), true],
    ["lost", () => Promise.reject(new TypeError("Failed to fetch")), false],
    ["a server error", () => Promise.resolve(reply(500, { error: "Internal server error" })), false],
  ])("after a save that was %s, the same value coming back is told apart from its own", async (_, answer, somebodyElses) => {
    h.fetcher.mockImplementationOnce(answer)
    const view = show()
    type("Name", "B")
    await save()
    type("Name", "B and C")
    view.rerender(ui({ name: "B" }))
    expect(screen.getByLabelText("Name")).toHaveValue("B and C")
    expect(screen.queryAllByText("Changed elsewhere to “B”. Save to replace it.")).toHaveLength(somebodyElses ? 1 : 0)
  })

  it("keeps the notice of a change that arrived while the save was running", async () => {
    let answer!: (v: unknown) => void
    h.fetcher.mockReturnValueOnce(new Promise((resolve) => { answer = resolve }))
    const view = show()
    type("Name", "Mine")
    await save()
    view.rerender(ui({ name: "Theirs" }))
    await act(async () => answer(reply(200, {})))
    expect(screen.getByText("Changed elsewhere to “Theirs”. Save to replace it.")).toBeInTheDocument()
  })
})
