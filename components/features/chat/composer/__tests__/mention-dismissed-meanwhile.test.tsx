import { useLayoutEffect, useRef } from "react"
import { afterEach, describe, expect, it } from "vitest"
import { act, cleanup, render, screen } from "@testing-library/react"

import { MentionAutocomplete } from "../mention-autocomplete"

// "@ri" finds both, "@ril" only Riley, so the list shows which text it was drawn for.
const members = [{ id: "m1", name: "Riley", slug: "riley" }, { id: "m2", name: "Rita", slug: "rita" }]

function Box({ text, escape = false }: { text: string; escape?: boolean }) {
  const ref = useRef<HTMLTextAreaElement>(null)
  // The new text is drawn, but the picker has not looked at it yet.
  useLayoutEffect(() => {
    if (escape) ref.current?.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }))
  }, [escape])
  return <><textarea ref={ref} value={text} readOnly /><MentionAutocomplete text={text} textareaRef={ref} members={members} onPick={() => {}} /></>
}

async function open() {
  const view = render(<Box text="@ri" />)
  const box = screen.getByRole<HTMLTextAreaElement>("textbox")
  box.setSelectionRange(3, 3)
  await act(async () => { box.dispatchEvent(new InputEvent("input", { bubbles: true })) })
  expect(screen.getAllByRole("option")).toHaveLength(2)
  return view
}

afterEach(cleanup)

describe("the mention picker when its text changes without typing", () => {
  it("follows the new text while it is open", async () => {
    const view = await open()
    await act(async () => { view.rerender(<Box text="@ril" />) })
    expect(screen.getAllByRole("option").map(option => option.textContent)).toEqual([expect.stringContaining("Riley")])
  })

  it("stays closed when Escape comes at the same moment", async () => {
    const view = await open()
    await act(async () => { view.rerender(<Box text="@ril" escape />) })
    expect(screen.queryByRole("listbox")).toBeNull()
  })
})
