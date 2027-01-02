import { useState } from "react"
import { act, fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { PromptInput } from "../prompt-input"
import { PromptInputTextarea } from "../prompt-input/prompt-input-textarea"

const submitted = vi.fn()
function Box() {
  const [text, setText] = useState("P")
  return <PromptInput onSubmit={submitted}><PromptInputTextarea value={text} onChange={(e) => setText(e.target.value)} /></PromptInput>
}
/** What the browser does to the field itself, without telling React. */
const put = (el: HTMLTextAreaElement, value: string) =>
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(el, value)

describe("PromptInputTextarea, a character composed from several keys", () => {
  it("stays when the browser ends the composition before it reports the text (Firefox)", () => {
    render(<Box />)
    const box = screen.getByRole("textbox") as HTMLTextAreaElement
    fireEvent.compositionStart(box)
    act(() => { put(box, "P\u0159"); box.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })) })
    act(() => { box.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertCompositionText" })) })
    expect(box.value).toBe("P\u0159")
  })

  it("does not send on the Enter that confirms the character", () => {
    render(<Box />)
    const box = screen.getByRole("textbox")
    fireEvent.compositionStart(box)
    fireEvent.keyDown(box, { key: "Enter" })
    expect(submitted).not.toHaveBeenCalled()
  })
})
