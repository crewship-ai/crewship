import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen } from "@testing-library/react"

import { LabelsDialog } from "../labels-dialog"

const h = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const labels = [
  { id: "l1", name: "bug", color: "#ef4444", label_group: null },
  { id: "l2", name: "docs", color: "#ef4444", label_group: null },
]
let answer: () => Promise<void>
let refresh: (over: Partial<(typeof labels)[number]>) => void

beforeEach(() => {
  h.fetcher.mockReset()
  h.fetcher.mockReturnValue(new Promise((resolve) => {
    answer = () => act(async () => resolve({ ok: true, status: 200, json: async () => ({}) }))
  }))
  const ui = (list: typeof labels) => <LabelsDialog open onOpenChange={vi.fn()} labels={list} workspaceId="ws1" onLabelsChanged={vi.fn()} />
  const view = render(ui(labels))
  refresh = (over) => view.rerender(ui([{ ...labels[0], ...over }, labels[1]]))
})

const name = () => screen.getByPlaceholderText("Label name")
const group = () => screen.getByPlaceholderText("Group (optional)")
const type = (box: HTMLElement, value: string) => fireEvent.change(box, { target: { value } })
const rename = () => {
  fireEvent.click(screen.getByRole("button", { name: /edit.*bug/i }))
  type(screen.getByDisplayValue("bug"), "defect")
  fireEvent.keyDown(screen.getByDisplayValue("defect"), { key: "Enter" })
}

describe("LabelsDialog, typing while a label is being saved", () => {
  it("keeps the next label's name and group", async () => {
    type(name(), "first")
    type(group(), "area")
    fireEvent.keyDown(name(), { key: "Enter" })
    type(name(), "second")
    type(group(), "team")
    await answer()
    expect(name()).toHaveValue("second")
    expect(group()).toHaveValue("team")
  })

  it("clears the fields that were sent", async () => {
    type(name(), "first")
    type(group(), "area")
    fireEvent.keyDown(name(), { key: "Enter" })
    await answer()
    expect(name()).toHaveValue("")
    expect(group()).toHaveValue("")
  })

  it("keeps a rename open when it was typed on", async () => {
    rename()
    type(screen.getByDisplayValue("defect"), "defects")
    await answer()
    expect(screen.getByDisplayValue("defects")).toBeInTheDocument()
  })

  it("keeps the edit of another label open", async () => {
    rename()
    fireEvent.click(screen.getByRole("button", { name: /edit.*docs/i }))
    await answer()
    expect(screen.getByDisplayValue("docs")).toBeInTheDocument()
  })

  it("closes a rename that was saved as it stands", async () => {
    rename()
    await answer()
    expect(screen.queryByDisplayValue("defect")).toBeNull()
  })

  it.each(["after", "before"])("sends only the changed name when a new colour lands %s the answer", async (when) => {
    rename()
    type(screen.getByDisplayValue("defect"), "defects")
    if (when === "before") refresh({ name: "defect", color: "#3b82f6" })
    await answer()
    if (when === "after") refresh({ name: "defect", color: "#3b82f6" })
    fireEvent.keyDown(screen.getByDisplayValue("defects"), { key: "Enter" })
    const sent = h.fetcher.mock.calls.map(([, init]) => JSON.parse(String(init.body)))
    expect(sent).toEqual([{ name: "defect" }, { name: "defects" }])
  })

  it("closes when a refresh lands during the save and nothing was typed on", async () => {
    rename()
    refresh({ name: "defect", color: "#3b82f6" })
    await answer()
    expect(screen.queryByDisplayValue("defect")).toBeNull()
  })
})
