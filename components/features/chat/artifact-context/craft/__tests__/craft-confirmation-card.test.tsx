import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn(), noteDocument: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("../../sheet/sheet-panel-context", () => ({ useSheetPanel: () => ({ noteDocument: api.noteDocument }) }))
import { CraftConfirmationCard } from "../craft-confirmation-card"
import { CraftConfirmationOutcomes } from "../craft-confirmation-outcome"

const reply = (body: unknown, status = 200) => ({ ok: status < 400, status, json: async () => body })
const card = (expiresAt: number) => <CraftConfirmationCard workspaceId="w" agentId="a" chatId="c" confirmation={{ id: "cfm_0123abcd", summary: "Add text to Contract.pdf", tool: "page_add_text", pageId: "page-1", baseVersion: 1, expiresAt }} />
const show = () => render(card(Date.now() + 600_000))

beforeEach(() => { api.fetch.mockReset(); api.noteDocument.mockReset() })
afterEach(cleanup)

it("shows the saved version after Confirm and opens the document", async () => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply({ state: "used", version: 2 }))
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Confirm" }))
  expect((await screen.findByRole("status")).textContent).toBe("Confirmed and saved as version 2.")
  // The document opens after the answer is on the screen, not in the same step.
  await waitFor(() => expect(api.noteDocument).toHaveBeenCalledWith("page-1"))
})

it("does not open the document for an old answer", async () => {
  api.fetch.mockResolvedValueOnce(reply({ state: "used", version: 2 }))
  show()
  await screen.findByRole("status")
  expect(api.noteDocument).not.toHaveBeenCalled()
})

it("says why nothing was changed", async () => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply({ state: "used", reason: "version_moved", message: "Nothing was changed: the document has a newer version." }))
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Confirm" }))
  expect((await screen.findByRole("status")).textContent).toBe("Nothing was changed: the document has a newer version.")
  expect(screen.queryByRole("button")).toBeNull()
  expect(api.noteDocument).not.toHaveBeenCalled()
})

it("offers another try for a change that is not finished", async () => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply({ state: "confirmed", reason: "engine_busy", message: "The change is not finished yet." })).mockResolvedValueOnce(reply({ state: "used", version: 2 }))
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Confirm" }))
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
  await waitFor(() => expect(screen.getByRole("status").textContent).toBe("Confirmed and saved as version 2."))
})

it("shows a cancelled and an expired question", async () => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply({ state: "declined" }))
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Cancel" }))
  expect((await screen.findByRole("status")).textContent).toBe("Cancelled. Nothing was changed.")
  cleanup()
  api.fetch.mockResolvedValueOnce(reply({ state: "expired" }))
  show()
  expect((await screen.findByRole("status")).textContent).toBe("This question expired. Nothing was changed.")
})

it("does not say expired while a confirmed change is still being made", async () => {
  let finish: (value: unknown) => void = () => {}
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const view = show()
  fireEvent.click(await screen.findByRole("button", { name: "Confirm" }))
  view.rerender(card(Date.now() - 1))
  expect(screen.getByRole("button", { name: "Saving…" })).toBeTruthy()
  expect(screen.queryByRole("status")).toBeNull()
  finish(reply({ state: "used", version: 2 }))
  expect((await screen.findByRole("status")).textContent).toBe("Confirmed and saved as version 2.")
})

const reply1 = (expiresAt = Date.now() + 600_000) => <>
  <CraftConfirmationCard workspaceId="w" agentId="a" chatId="c" group="run-1" confirmation={{ id: "cfm_0123abcd", summary: "Add text to Contract.pdf", tool: "page_add_text", pageId: "page-1", baseVersion: 1, expiresAt }} />
  <p>The change is not saved yet.</p>
  <CraftConfirmationOutcomes group="run-1" />
</>
const last = () => screen.queryByTestId("craft-confirmation-outcomes")

it.each([
  ["Confirm", { state: "used", version: 6 }, "Confirmed and saved as version 6."],
  ["Confirm", { state: "used", message: "Nothing was changed: the document has a newer version." }, "Nothing was changed: the document has a newer version."],
  ["Cancel", { state: "declined" }, "Cancelled. Nothing was changed."],
])("after %s the result is the last word, under the agent's unchanged reply (%o)", async (button, answer, text) => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply(answer))
  render(reply1())
  const press = await screen.findByRole("button", { name: button })
  expect(last()).toBeNull()
  fireEvent.click(press)
  await waitFor(() => expect(last()?.textContent).toBe(`${text} The agent wrote its reply before it could know this.`))
  const said = screen.getByText("The change is not saved yet.")
  expect(said.compareDocumentPosition(last()!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
})

it("an open question expires by itself and says so under the reply; another reply says nothing", async () => {
  vi.useFakeTimers()
  try {
    api.fetch.mockResolvedValue(reply({ state: "pending" }))
    render(<>{reply1(Date.now() + 1000)}<CraftConfirmationOutcomes group="run-2" /></>)
    await act(async () => { await vi.advanceTimersByTimeAsync(10) })
    expect(screen.getByRole("button", { name: "Confirm" })).toBeTruthy()
    expect(last()).toBeNull()
    await act(async () => { await vi.advanceTimersByTimeAsync(1500) })
    expect(screen.queryByRole("button")).toBeNull()
    expect(screen.getAllByTestId("craft-confirmation-outcomes")).toHaveLength(1)
    expect(last()?.textContent).toContain("This question expired. Nothing was changed.")
  } finally { vi.useRealTimers() }
})

it("says nothing under the reply to somebody who was not asked", async () => {
  api.fetch.mockResolvedValueOnce(reply({}, 404))
  render(reply1())
  await waitFor(() => expect(screen.queryByRole("group")).toBeNull())
  expect(last()).toBeNull()
})

it.each([
  ["the answer given there", reply({ state: "declined" }), "Cancelled. Nothing was changed."],
  ["that it was answered, when the answer cannot be read", reply({}, 503), "This question was already answered in another window."],
])("shows %s once another window answered, and asks no more", async (_, now, text) => {
  api.fetch.mockResolvedValueOnce(reply({ state: "pending" })).mockResolvedValueOnce(reply({ code: "confirmation_answered" }, 409)).mockResolvedValueOnce(now)
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Confirm" }))
  await waitFor(() => expect(screen.getByRole("status").textContent).toBe(text))
  await waitFor(() => expect(api.fetch).toHaveBeenCalledTimes(3))
  expect(screen.queryByRole("button")).toBeNull()
  expect(screen.queryByRole("alert")).toBeNull()
})
