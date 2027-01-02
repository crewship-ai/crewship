import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, within } from "@testing-library/react"

import { SecretSettings, type SettingsCredential } from "../secret-settings"

const h = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher }))
vi.mock("../brand-picker", () => ({ BrandPicker: () => null }))

const secret: SettingsCredential = {
  id: "c1", name: "Deploy key", description: "Old", type: "SECRET", provider: "NONE", scope: "WORKSPACE",
  tags: ["ops"], token_expires_at: null, username: null, created_at: "2026-01-01T00:00:00Z", agent_names: [],
}
const ui = (over: Partial<SettingsCredential> = {}) => (
  <SecretSettings workspaceId="ws" credential={{ ...secret, ...over }} isLogin={false} canUpdate canDelete={false}
    crewsById={{}} knownTags={[]} fields={[]} onRefresh={vi.fn()} onDeleted={vi.fn()} dependents={null} />
)
const description = () => screen.getByLabelText("Description")
const type = (box: HTMLElement, value: string) => fireEvent.change(box, { target: { value } })
const bar = () => within(screen.getByRole("region", { name: "Unsaved changes" }))
/** The bar starts the write a tick after the click; wait until it is on its way. */
const save = async () => {
  await act(async () => { fireEvent.click(bar().getByRole("button", { name: "Save" })) })
  expect(h.fetcher).toHaveBeenCalledTimes(1)
}
let answer: () => Promise<void>

beforeEach(() => {
  h.fetcher.mockReset()
  h.fetcher.mockReturnValue(new Promise((resolve) => {
    answer = () => act(async () => resolve({ ok: true, status: 200, json: async () => ({}) }))
  }))
})

describe("SecretSettings, a refresh while the details are being edited", () => {
  it("keeps the typed description and takes the other fields", () => {
    const view = render(ui())
    type(description(), "Mine")
    view.rerender(ui({ name: "Renamed by somebody", description: "Theirs" }))
    expect(description()).toHaveValue("Mine")
    expect(screen.getByLabelText("Name")).toHaveValue("Renamed by somebody")
  })

  it("keeps what was typed on during the save as the next edit", async () => {
    const view = render(ui())
    type(description(), "Sent")
    await save()
    type(description(), "Sent and more")
    await answer()
    view.rerender(ui({ description: "Sent" }))
    expect(description()).toHaveValue("Sent and more")
    expect(screen.getByText(/unsaved change/)).toBeInTheDocument()
  })

  it("keeps the old value put back during the save", async () => {
    const view = render(ui())
    type(description(), "Sent")
    await save()
    type(description(), "Old")
    await answer()
    view.rerender(ui({ description: "Sent" }))
    expect(description()).toHaveValue("Old")
  })

  it("leaves nothing unsaved when nothing was typed on, with a tag still in the field", async () => {
    const view = render(ui())
    type(description(), "Sent")
    type(screen.getByLabelText("Tags"), "prod")
    await save()
    await answer()
    view.rerender(ui({ description: "Sent!", tags: ["ops", "prod"] }))
    expect(description()).toHaveValue("Sent!")
    expect(screen.getByLabelText("Tags")).toHaveValue("")
    expect(screen.getByLabelText("Remove tag prod")).toBeInTheDocument()
    expect(screen.queryByText(/unsaved change/)).toBeNull()
  })

  it("keeps the next tag typed during the save", async () => {
    render(ui())
    type(description(), "Sent")
    await save()
    type(screen.getByLabelText("Tags"), "next")
    await answer()
    expect(screen.getByLabelText("Tags")).toHaveValue("next")
  })

  it("discards to what was saved, not to what it was before", async () => {
    const view = render(ui())
    type(description(), "Sent")
    await save()
    type(description(), "Sent and more")
    await answer()
    fireEvent.click(bar().getByRole("button", { name: /discard/i }))
    expect(description()).toHaveValue("Sent")
    view.rerender(ui({ description: "Sent" }))
    expect(description()).toHaveValue("Sent")
  })

  it.each(["after", "before"])("merges tags with somebody else's when the refresh lands %s the answer", async (when) => {
    const view = render(ui())
    type(screen.getByLabelText("Tags"), "prod")
    await save()
    type(screen.getByLabelText("Tags"), "next")
    const refresh = () => view.rerender(ui({ tags: ["ops", "prod", "remote"], description: "Theirs" }))
    if (when === "before") refresh()
    await answer()
    if (when === "after") refresh()
    expect(screen.getByLabelText("Tags")).toHaveValue("next")
    await act(async () => { fireEvent.click(bar().getByRole("button", { name: "Save" })) })
    expect(JSON.parse(String(h.fetcher.mock.calls[1][1].body))).toMatchObject({ tags: ["ops", "prod", "remote", "next"], expected: { tags: ["ops", "prod", "remote"] } })
  })

  it("keeps a removed tag removed when somebody else adds one", () => {
    const view = render(ui())
    fireEvent.click(screen.getByLabelText("Remove tag ops"))
    view.rerender(ui({ tags: ["ops", "remote"] }))
    expect(screen.queryByLabelText("Remove tag ops")).toBeNull()
    expect(screen.getByLabelText("Remove tag remote")).toBeInTheDocument()
  })

  it("does not send a saved field again before the refresh", async () => {
    render(ui())
    type(description(), "Sent")
    await save()
    type(screen.getByLabelText("Name"), "Renamed")
    await answer()
    await act(async () => { fireEvent.click(bar().getByRole("button", { name: "Save" })) })
    expect(JSON.parse(String(h.fetcher.mock.calls[1][1].body))).toEqual({ name: "Renamed", expected: { name: "Deploy key" } })
  })
})
