import { useState } from "react"
import { act, cleanup, fireEvent, render, renderHook, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import { usePatchEntity } from "@/components/features/crews/canvas-base"
import { savedUnseen } from "@/lib/uncertain-write"

import { EditableField } from "../editable-field"

const http = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async (real) => ({ ...(await real<typeof import("@/lib/api-fetch")>()), apiFetch: http.apiFetch }))

// Every save waits here until the test answers it.
let sent: { text: string; ok: () => Promise<void>; fail: (err: Error) => Promise<void> }[] = []
beforeEach(() => { sent = [] })
afterEach(cleanup)

const OPTIONS = ["a", "b", "c"].map((value) => ({ value, label: value.toUpperCase() }))

let theirs: (text: string) => void = () => {}

/** A page that shows what the server confirmed, like the crew's settings. */
function Page({ start = "Old", select = false }: { start?: string; select?: boolean }) {
  const [value, setValue] = useState(start)
  theirs = (text) => act(() => setValue(text))
  const onSave = (text: string) => new Promise<void>((resolve, reject) => {
    sent.push({
      text,
      ok: () => act(async () => { setValue(text); resolve() }),
      fail: (err) => act(async () => { reject(err) }),
    })
  })
  return <EditableField value={value} onSave={onSave} ariaLabel="Name" options={select ? OPTIONS : undefined} />
}

const box = () => screen.getByRole("textbox", { name: "Name" })
const open = () => { fireEvent.click(screen.getByRole("button")); return box() }
const type = (text: string) => fireEvent.change(box(), { target: { value: text } })
const leave = () => { act(() => box().blur()) }
const texts = () => sent.map((s) => s.text)

describe("text typed around a save", () => {
  it("closes on the saved text when nothing more was typed", async () => {
    render(<Page />)
    open(); type("First"); leave()
    await sent[0].ok()
    expect(screen.getByRole("button")).toHaveTextContent("First")
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("keeps what is typed while the save runs, and saves it when the field is left", async () => {
    render(<Page />)
    open(); type("First"); leave()
    act(() => box().focus()); type("Later")
    await sent[0].ok()
    expect(box()).toHaveValue("Later")
    leave()
    expect(texts()).toEqual(["First", "Later"])
    await sent[1].ok()
    expect(screen.getByRole("button")).toHaveTextContent("Later")
  })

  it("left again before the answer: the later text goes out after the first, never beside it", async () => {
    render(<Page />)
    open(); type("First"); leave()
    act(() => box().focus()); type("Later"); leave()
    expect(texts()).toEqual(["First"])
    await sent[0].ok()
    expect(texts()).toEqual(["First", "Later"])
    act(() => box().focus()); type("Last")
    await sent[1].ok()
    expect(box()).toHaveValue("Last")
    leave()
    expect(texts()).toEqual(["First", "Later", "Last"])
  })

  it("a third text typed before the first answer stays while the second goes out, and is saved when the field is left", async () => {
    render(<Page />)
    open(); type("First"); leave()
    act(() => box().focus()); type("Later"); leave()
    act(() => box().focus()); type("Third")
    await sent[0].ok()
    expect(texts()).toEqual(["First", "Later"])
    await sent[1].ok()
    expect(box()).toHaveValue("Third")
    leave()
    expect(texts()).toEqual(["First", "Later", "Third"])
  })

  it.each([
    ["an unreadable answer", savedUnseen(), "Save again to be sure"],
    ["a refusal", Object.assign(new Error("Name is taken"), { status: 409 }), "Name is taken"],
  ])("%s keeps the text, says why, and can be saved again", async (_, err, said) => {
    render(<Page />)
    open(); type("First"); leave()
    await sent[0].fail(err)
    expect(box()).toHaveValue("First")
    expect(screen.getByRole("alert")).toHaveTextContent(said)
    act(() => box().focus()); leave()
    expect(texts()).toEqual(["First", "First"])
    await sent[1].ok()
    expect(screen.getByRole("button")).toHaveTextContent("First")
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("after an unseen save the old text is sent too, but not by only opening the field", async () => {
    render(<Page />)
    open(); type("First"); leave()
    await sent[0].fail(savedUnseen())
    fireEvent.keyDown(box(), { key: "Escape" })
    expect(screen.getByRole("alert")).toBeInTheDocument()
    open(); leave()
    expect(texts()).toEqual(["First"])
    open(); type("Other"); type("Old"); leave()
    expect(texts()).toEqual(["First", "Old"])
  })

  it("Escape drops a refused text and the later one, and saves nothing more", async () => {
    render(<Page />)
    open(); type("First"); leave()
    act(() => box().focus()); type("Later")
    fireEvent.keyDown(box(), { key: "Escape" })
    await sent[0].fail(Object.assign(new Error("Name is taken"), { status: 409 }))
    expect(screen.getByRole("button")).toHaveTextContent("Old")
    open(); leave()
    expect(texts()).toEqual(["First"])
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("saves nothing when nothing changed", () => {
    render(<Page />)
    open(); leave()
    open(); type("New"); type("Old"); leave()
    expect(texts()).toEqual([])
  })
})

describe("somebody else changes the value while the field is open", () => {
  it("a text that was not confirmed is not saved over it by leaving the field, only by Enter", async () => {
    render(<Page />)
    open(); type("First"); leave()
    await sent[0].fail(savedUnseen())
    theirs("Theirs")
    expect(box()).toHaveValue("First")
    expect(screen.getByRole("alert")).toHaveTextContent("changed to “Theirs”")
    act(() => box().focus()); leave()
    expect(texts()).toEqual(["First"])
    expect(box()).toHaveValue("First")
    act(() => box().focus()); fireEvent.keyDown(box(), { key: "Enter" })
    expect(texts()).toEqual(["First", "First"])
  })

  it("the same when the change arrives before the answer; Escape keeps theirs", async () => {
    render(<Page />)
    open(); type("First"); leave()
    theirs("Theirs")
    await sent[0].fail(savedUnseen())
    act(() => box().focus()); leave()
    expect(texts()).toEqual(["First"])
    fireEvent.keyDown(box(), { key: "Escape" })
    expect(screen.getByRole("button")).toHaveTextContent("Theirs")
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it.each([
    ["an unreadable answer", savedUnseen()],
    ["a refusal", Object.assign(new Error("Name is taken"), { status: 409 })],
  ])("a later text waiting behind %s is not sent over it", async (_, err) => {
    render(<Page />)
    open(); type("First"); leave()
    act(() => box().focus()); type("Later"); leave()
    theirs("Remote")
    await sent[0].fail(err)
    expect(texts()).toEqual(["First"])
    expect(box()).toHaveValue("Later")
    expect(screen.getByRole("alert")).toHaveTextContent("changed to “Remote” meanwhile")
    act(() => box().focus()); fireEvent.keyDown(box(), { key: "Enter" })
    expect(texts()).toEqual(["First", "Later"])
  })

  it.each(["leaving", "Enter"])("a text typed before it arrived is not sent over it by %s, only by Enter after the notice", (how) => {
    render(<Page />)
    open(); type("Local"); theirs("Remote")
    if (how === "Enter") fireEvent.keyDown(box(), { key: "Enter" })
    else leave()
    expect(texts()).toEqual([])
    expect(box()).toHaveValue("Local")
    expect(screen.getByRole("alert")).toHaveTextContent("changed to “Remote” meanwhile")
    act(() => box().focus()); type("Local 2"); leave()
    expect(texts()).toEqual([])
    act(() => box().focus()); fireEvent.keyDown(box(), { key: "Enter" })
    expect(texts()).toEqual(["Local 2"])
  })

  it("the unconfirmed text turns up on the server: it is saved, nothing goes out again", async () => {
    render(<Page />)
    open(); type("First"); leave()
    await sent[0].fail(savedUnseen())
    theirs("First")
    expect(screen.getByRole("button")).toHaveTextContent("First")
    expect(screen.queryByRole("alert")).toBeNull()
    expect(texts()).toEqual(["First"])
  })

  it("the old text is never sent over it: untouched the field follows, typed back it closes", () => {
    render(<Page />)
    open(); theirs("Theirs")
    expect(box()).toHaveValue("Theirs")
    type("X"); theirs("Newer"); type("Theirs"); leave()
    expect(texts()).toEqual([])
    expect(screen.getByRole("button")).toHaveTextContent("Newer")
  })
})

describe("a choice made around a save", () => {
  const pick = (value: string) => fireEvent.change(screen.getByRole("combobox"), { target: { value } })

  it("shows the choice at once and sends the next one after it", async () => {
    render(<Page start="a" select />)
    pick("b"); pick("c")
    expect(screen.getByRole("combobox")).toHaveValue("c")
    expect(texts()).toEqual(["b"])
    await sent[0].ok()
    expect(texts()).toEqual(["b", "c"])
    await sent[1].ok()
    expect(screen.getByRole("combobox")).toHaveValue("c")
  })

  it("falls back and says why when it was not saved, and can be made again", async () => {
    render(<Page start="a" select />)
    pick("b")
    await sent[0].fail(savedUnseen())
    expect(screen.getByRole("combobox")).toHaveValue("a")
    expect(screen.getByRole("alert")).toHaveTextContent("Save again to be sure")
    pick("b")
    expect(texts()).toEqual(["b", "b"])
  })
})

it.each([
  ["breaks off", '{"id":"c1","na'],
  ["is empty", "{}"],
  ["is another record", '{"id":"c2","name":"First"}'],
])("a change whose answer %s is said as unconfirmed, and the page keeps its record", async (_, answer) => {
  http.apiFetch.mockResolvedValue(new Response(answer, { status: 200 }))
  const setEntity = vi.fn()
  const onChanged = vi.fn()
  const { result } = renderHook(() => usePatchEntity<{ id: string }>({
    workspaceId: "w1", entity: { id: "c1" }, patchUrl: (c) => `/api/v1/crews/${c.id}`, setEntity, onChanged,
  }))
  await expect(result.current({ name: "First" })).rejects.toThrow("Save again to be sure")
  expect(setEntity).not.toHaveBeenCalled()
  expect(onChanged).not.toHaveBeenCalled()
})
