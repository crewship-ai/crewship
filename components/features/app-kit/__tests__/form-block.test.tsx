import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ data: {} as object, fetch: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => state.data }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-proposals", () => ({ useArtifactProposals: () => null }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: state.fetch }))

import { AUTH_EVENT } from "@/lib/api-fetch"
import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"
import { accessTo, type AppKitAccess } from "../context"

const BAD = `<img src=x onerror=alert(1)><a href="javascript:alert(1)">x</a>`
const FORM = { id: "visit", type: "form", title: "Visit", collection: "rows", submit: "Save visit", fields: [
  { name: "house", label: "House", kind: "text", required: true }, { name: "people", label: "People", kind: "number" },
  { name: "day", label: "Day", kind: "date" }, { name: "phase", label: "Phase", kind: "choice", options: ["Plan", "Work"] },
  { name: "done", label: "Done", kind: "yes_no" }, { name: "constructor", label: "Note", kind: "long_text" },
] }
const OPEN: AppKitAccess = { forms: "open", remove: true }
const rows = (documents: Record<string, Record<string, unknown>>) => {
  state.data = { pending: false, collections: [{ collection: "rows", code_version: 3, documents: Object.entries(documents).map(([id, value]) => ({ id, version: 2, value, updated_at: "2026-12-01T00:00:00Z", source_label: "You", source_kind: "human" })) }] }
}
function open(access: AppKitAccess | undefined = OPEN, more: unknown[] = [], lang = "en") {
  const client = new QueryClient()
  const tree = (version = 3, title = "T", pageId = "p1", options = ["Plan", "Work"]) => {
    const form = { ...FORM, fields: FORM.fields.map(field => field.kind === "choice" ? { ...field, options } : field) }
    const files = [
      { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title, lang, screens: [{ id: "s", title: "S", blocks: [form, ...more] }] }) },
      { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["rows"]}` },
    ]
    return <QueryClientProvider client={client}><AppKitView check={checkApp(files)} pageId={pageId} files={files} screen="" onScreen={() => {}} access={access} source={{ workspaceId: "w", slug: "@p1", version, files: [] }} /></QueryClientProvider>
  }
  return { ...render(tree()), tree }
}
const answer = (status: number, body: object) => state.fetch.mockResolvedValueOnce(new Response(JSON.stringify(body), { status }))
const type = (label: RegExp | string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
const send = () => fireEvent.click(screen.getByRole("button", { name: "Save visit" }))
const sent = (call = 0) => JSON.parse(state.fetch.mock.calls[call][1].body)

beforeEach(() => { rows({}); window.dispatchEvent(new Event(AUTH_EVENT)) })
afterEach(() => { cleanup(); state.fetch.mockReset() })

describe("a form", () => {
  it("that keeps one set of answers for each person shows a member its questions, and takes no answer", () => {
    open(OPEN, [{ id: "wishes", type: "form", title: "Wishes", answers: true, fields: [{ name: "style", label: "Style", kind: "text" }] }])
    expect(screen.getByText("Wishes")).toBeInTheDocument()
    expect(screen.getByLabelText("Style")).toBeDisabled()
    expect(screen.getByText("Preview: your client can fill in this form and send it.")).toBeInTheDocument()
    expect(screen.getAllByRole("button", { name: /send|save/i })).toEqual([screen.getByRole("button", { name: "Save visit" })])
  })
  it("sends typed answers with the version on screen and starts anew", async () => {
    open()
    type(/House/, "Lake"); type("People", "12.5"); type("Day", "2026-12-20"); type("Phase", "Work"); type("Note", "a note")
    fireEvent.click(screen.getByLabelText("No"))
    // Who will read the answers is said before they are sent.
    expect(screen.getByText(/Everyone in the workspace who can open this App/)).toBeInTheDocument()
    answer(200, { id: "f-1", repeated: false })
    send()
    expect(await screen.findByText("Saved.")).toBeInTheDocument()
    expect(state.fetch.mock.calls[0][0]).toBe("/api/v1/pages/%40p1/artifact/forms/visit?workspace_id=w")
    expect(sent()).toEqual({ version: 3, key: expect.stringMatching(/^[A-Za-z0-9_-]{16,64}$/), values: { house: "Lake", people: 12.5, day: "2026-12-20", phase: "Work", done: false, constructor: "a note" } })
    expect(screen.getByLabelText(/House/)).toHaveValue("")
    type(/House/, "Forest")
    answer(200, { id: "f-2", repeated: false })
    send()
    await waitFor(() => expect(state.fetch).toHaveBeenCalledTimes(2))
    expect(sent(1).values).toEqual({ house: "Forest" })
    expect(sent(1).key).not.toBe(sent().key)
  })

  it("shows every problem at its field and keeps the answers", async () => {
    open()
    type("People", "1,250"); type("Note", "long")
    answer(400, { code: "form_invalid", problems: [{ field: "house", code: "required" }, { field: "people", code: "type" }, { field: "constructor", code: "long", limit: 4000 }] })
    send()
    expect(await screen.findByText("Fill this in.")).toBeInTheDocument()
    // Never read as 1.25 or 1250.
    expect(sent().values.people).toBe("1,250")
    expect(screen.getByLabelText(/House/)).toHaveFocus()
    expect(screen.getByLabelText("People")).toHaveAccessibleDescription("Write a number, for example 1250.5.")
    expect(screen.getByLabelText("Note")).toHaveAccessibleDescription("Shorten this to 4000 characters.")
    expect(screen.getByLabelText("People")).toHaveValue("1,250")
  })

  it("reads a decimal comma in a Czech App, and never guesses what a dot means", async () => {
    open(OPEN, [], "cs")
    type("People", "1.250")
    answer(400, { code: "form_invalid", problems: [{ field: "people", code: "type" }] })
    send()
    expect(await screen.findByText("Napište číslo, například 1250,5.")).toBeInTheDocument()
    expect(sent().values.people).toBe("1.250")
    type("People", "1 250,5")
    answer(200, { id: "f-1", repeated: false })
    send()
    expect(await screen.findByText("Uloženo.")).toBeInTheDocument()
    expect(sent(1).values.people).toBe(1250.5)
  })

  it("sends the same key again when it is not certain that it was saved", async () => {
    open()
    type(/House/, "Lake")
    state.fetch.mockRejectedValueOnce(new TypeError("network"))
    send()
    expect(await screen.findByText(/It is not certain/)).toBeInTheDocument()
    answer(200, { id: "f-1", repeated: true })
    send()
    expect(await screen.findByText("Saved.")).toBeInTheDocument()
    expect(sent(1)).toEqual(sent(0))
  })

  it("does not claim that nothing was saved after an answer was lost", async () => {
    open()
    type(/House/, "Lake")
    state.fetch.mockRejectedValueOnce(new TypeError("network"))
    send()
    expect(await screen.findByText(/It is not certain/)).toBeInTheDocument()
    answer(409, { code: "form_changed" })
    send()
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(/whether the first try was saved/))
    expect(screen.getByRole("alert")).not.toHaveTextContent(/Nothing was saved/)
  })

  it("drops what it said, and an option that is gone, with a new version", async () => {
    const { rerender, tree } = open()
    type("Phase", "Work"); type(/House/, "Lake")
    answer(409, { code: "form_changed" })
    send()
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(/has changed since/))
    rerender(tree(4, "T", "p1", ["Plan"]))
    expect(screen.getByRole("alert")).toBeEmptyDOMElement()
    expect(screen.getByLabelText("Phase")).toHaveValue("")
    answer(200, { id: "f-1", repeated: false })
    send()
    expect(await screen.findByText("Saved.")).toBeInTheDocument()
    expect(sent(1)).toMatchObject({ version: 4, values: { house: "Lake" } })
    expect(sent(1).values).not.toHaveProperty("phase")
  })

  it("sends once however often the button is pressed", async () => {
    open()
    type(/House/, "Lake")
    let finish = (_: Response) => {}
    state.fetch.mockReturnValueOnce(new Promise<Response>(resolve => { finish = resolve }))
    send()
    fireEvent.click(await screen.findByRole("button", { name: "Sending" }))
    finish(new Response(`{"id":"f-1","repeated":false}`))
    expect(await screen.findByText("Saved.")).toBeInTheDocument()
    expect(state.fetch).toHaveBeenCalledTimes(1)
  })

  it.each([[409, {}, /has changed since/], [429, {}, /Too many entries/], [413, {}, /no room/], [413, { code: "form_too_long" }, /too long together/], [404, {}, /can no longer/], [500, {}, /not certain/], [400, { code: "form_invalid", problems: [{ field: "", code: "empty" }] }, /at least one/]])("says what to do after %i", async (status, body, says) => {
    open()
    type(/House/, "Lake")
    answer(status, body)
    send()
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(says))
    expect(screen.getByLabelText(/House/)).toHaveValue("Lake")
  })
})

describe("what is typed", () => {
  it("survives new data, a new version and leaving the App, and belongs to one App", () => {
    const { rerender, tree, unmount } = open()
    type(/House/, "Lake")
    rows({ a: { house: "New" } })
    rerender(tree())
    expect(screen.getByLabelText(/House/)).toHaveValue("Lake")
    rerender(tree(4, "Another title"))
    expect(screen.getByLabelText(/House/)).toHaveValue("Lake")
    unmount()
    const again = open()
    expect(screen.getByLabelText(/House/)).toHaveValue("Lake")
    again.rerender(again.tree(3, "T", "p2"))
    expect(screen.getByLabelText(/House/)).toHaveValue("")
  })
  it("is forgotten when the session ends", () => {
    const { unmount } = open()
    type(/House/, "Lake")
    unmount()
    window.dispatchEvent(new Event(AUTH_EVENT))
    open()
    expect(screen.getByLabelText(/House/)).toHaveValue("")
  })
})

describe("who may do what", () => {
  it("follows the right to write and the version", () => {
    expect(accessTo(true, 5, 5, 4)).toEqual({ forms: "open", remove: true })
    expect(accessTo(true, 4, 5, 4)).toEqual({ forms: "open", remove: false })
    expect(accessTo(true, 3, 5, 4)).toEqual({ forms: "old", remove: false })
    expect(accessTo(false, 5, 5, 5)).toEqual({ forms: "closed", remove: false })
  })
  it("offers no fields and no entries to the others", () => {
    rows({ a: { house: "Lake" } })
    const table = { id: "t", type: "table", title: "Table", source: { collection: "rows" }, columns: [{ field: "house", label: "Home" }] }
    // Not the title, not a sentence about it, nor what held nothing else.
    open({ forms: "closed", remove: false }, [table, { id: "wrap", type: "section", title: "Only for the team", blocks: [{ ...FORM, id: "inner" }] }])
    expect(screen.getByText("Table")).toBeInTheDocument()
    expect(screen.queryByText("Visit")).toBeNull()
    expect(screen.queryByText("Only for the team")).toBeNull()
    expect(screen.queryByText(/who can edit this App/)).toBeNull()
    expect(screen.queryByRole("textbox")).toBeNull()
    expect(screen.queryByText(/Manage entries/)).toBeNull()
    cleanup()
    open({ forms: "closed", remove: false })
    expect(screen.getByText(/nothing here for you to read/)).toBeInTheDocument()
    cleanup()
    open()
    expect(screen.getByText(/Only the owner and people who can edit this App see this form/)).toBeInTheDocument()
    cleanup()
    open({ forms: "old", remove: false })
    expect(screen.getByText(/earlier version/)).toBeInTheDocument()
  })
})

describe("entries", () => {
  const show = () => { const list = screen.getByText(/Manage entries/).closest("details")!; list.open = true; fireEvent(list, new Event("toggle")); return list }

  it("are only ever text, in the list, a table and cards", () => {
    rows({ a: { house: BAD, constructor: BAD } })
    const { container } = open(OPEN, [
      { id: "t", type: "table", title: "Table", source: { collection: "rows" }, columns: [{ field: "house", label: "House" }] },
      { id: "c", type: "cards", source: { collection: "rows" }, fields: { title: "house", text: "constructor" } },
    ])
    show()
    expect(screen.getAllByText(BAD).length).toBeGreaterThanOrEqual(5)
    expect(container.querySelector("img, a, [onerror], [href]")).toBeNull()
  })

  it("are deleted only after a second click, newest first", async () => {
    rows({ a: { house: "Old", sent_at: "2026-12-01T10:00:00Z" }, b: { house: "New", sent_at: "2026-12-02T10:00:00Z" } })
    open()
    const list = show()
    const items = within(list).getAllByRole("listitem")
    expect(items[0]).toHaveTextContent("New")
    fireEvent.click(within(items[0]).getByRole("button", { name: "Delete" }))
    expect(within(items[0]).getByRole("button", { name: "Keep" })).toHaveFocus()
    fireEvent.click(within(items[0]).getByRole("button", { name: "Keep" }))
    expect(within(items[0]).getByRole("button", { name: "Delete" })).toHaveFocus()
    fireEvent.click(within(items[0]).getByRole("button", { name: "Delete" }))
    expect(state.fetch).not.toHaveBeenCalled()
    answer(200, { deleted: true })
    fireEvent.click(within(items[0]).getByRole("button", { name: "Delete" }))
    expect(await screen.findByText("Deleted.")).toBeInTheDocument()
    expect(state.fetch.mock.calls[0]).toEqual(["/api/v1/pages/%40p1/artifact/data/rows/b?workspace_id=w&version=3&if_version=2", expect.objectContaining({ method: "DELETE" })])
  })

  it.each([["artifact_data_refreshing", /being refreshed/], ["artifact_data_conflict", /has changed/], ["artifact_version_conflict", /newer version/]])("stay after %s", async (code, says) => {
    rows({ a: { house: "Lake" } })
    open()
    const list = show()
    fireEvent.click(within(list).getByRole("button", { name: "Delete" }))
    answer(409, { code })
    fireEvent.click(within(list).getByRole("button", { name: "Delete" }))
    expect(await screen.findByText(says)).toBeInTheDocument()
  })

  it("show who wrote them when the form said that they would", () => {
    const cards = [{ id: "c", type: "cards", source: { collection: "rows" }, fields: { title: "house" } }]
    const entry = (id: string, more: object) => ({ id, version: 1, value: { house: id }, updated_at: "2026-12-01T10:00:00Z", source_label: "Contributor", source_kind: "human", ...more })
    state.data = { pending: false, collections: [{ collection: "rows", code_version: 3, documents: [
      entry("by-person", { author: { name: BAD, kind: "member" } }), entry("by-agent", { author: { name: "", kind: "agent" } }), entry("by-nobody", {}),
    ] }] }
    const { container } = open({ forms: "open", remove: false }, cards)
    const card = (name: string) => screen.getByText(name).closest("li")!
    expect(card("by-person")).toHaveTextContent(BAD)
    expect(card("by-agent")).toHaveTextContent(/2026.* · Agent/)
    expect(card("by-nobody").querySelector("time")).toBeNull()
    expect(container.querySelector("img, a, [onerror], [href]")).toBeNull()
    expect(screen.queryByText(/Your name is shown with it/)).toBeNull()
    cleanup()
    // The date the author of the App chose, also for an entry nobody signed.
    const day = entry("by-date", {})
    state.data = { pending: false, collections: [{ collection: "rows", code_version: 3, documents: [{ ...day, value: { house: "by-date", at: "2027-04-08T12:30:00Z" } }] }] }
    open(OPEN, [{ ...cards[0], fields: { title: "house", date: "at" } }])
    expect(screen.getByText("Apr 8, 2027")).toHaveAttribute("datetime", "2027-04-08T12:30:00Z")
    cleanup()
    open(OPEN, [{ ...FORM, id: "diary", title: "Diary", submit: "Add", author: true }])
    expect(screen.getAllByText(/Your name is shown with it/)).toHaveLength(1)
  })
})
