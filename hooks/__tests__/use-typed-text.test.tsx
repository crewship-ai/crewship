// A field that owns its text while the address, which answers late, catches up.
import { useState } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { useTypedText } from "../use-typed-text"

type Address = { q: string; view: string }
let answers: (() => void)[]
let arrive: (next: Partial<Address>) => void
let bar: string

function Field({ start }: { start: Address }) {
  const [address, setAddress] = useState(start)
  arrive = (next) => setAddress((was) => ({ ...was, ...next }))
  const { text, write, field } = useTypedText<HTMLDivElement>(address.q, address.view, () => bar)
  const ask = (next: Address) => { write(next.q, next.view); answers.push(() => setAddress(next)) }
  return <>
    <div {...field}><input value={text} onChange={(e) => ask({ q: e.target.value, view: start.view === "hidden" ? "all" : address.view })} /></div>
    <button onClick={() => ask({ q: text, view: "mine" })}>Mine</button>
    <button onClick={() => ask({ q: "", view: address.view })}>Clear</button>
  </>
}
const open = (start: Partial<Address> = {}) => { render(<Field start={{ q: "", view: "all", ...start }} />); act(() => field().focus()) }
const field = () => screen.getByRole("textbox")
const type = (...values: string[]) => { for (const value of values) fireEvent.change(field(), { target: { value } }) }
const answer = (n: number) => act(() => answers[n]())
const back = (q: string) => { bar = q; act(() => { window.dispatchEvent(new PopStateEvent("popstate")) }) }
const leave = () => act(() => field().blur())

const pass = (ms: number) => act(() => { vi.advanceTimersByTime(ms) })

beforeEach(() => { vi.useFakeTimers(); answers = []; bar = "" })
afterEach(() => { vi.useRealTimers() })

describe("useTypedText", () => {
  it.each([
    ["two letters", ["P", "Př"]],
    ["a letter deleted again before the first answer", ["P", ""]],
    ["a deleted letter and a new one", ["P", "", "Q"]],
    ["the same letter typed twice", ["P", "", "P"]],
    ["a text typed again after another", ["P", "Pr", "P"]],
  ])("keeps %s through every late answer", (_name, values) => {
    open()
    type(...values)
    const last = values[values.length - 1]
    expect(field()).toHaveValue(last)
    for (const n of answers.keys()) {
      answer(n)
      expect(field()).toHaveValue(last)
    }
  })

  it("goes Back to the empty address right after the first answer", () => {
    open()
    type("P", "", "P")
    answer(0)
    back("")
    act(() => arrive({ q: "" }))
    expect(field()).toHaveValue("")
  })

  it("goes Back while an answer is on its way, with the caret in the field", () => {
    open({ q: "old" })
    type("oldP")
    back("before")
    expect(field()).toHaveValue("before")
    act(() => arrive({ q: "before" }))
    expect(field()).toHaveValue("before")
  })

  it("follows an address whose other part changed", () => {
    open()
    type("P")
    answer(0)
    act(() => arrive({ q: "linked", view: "mine" }))
    expect(field()).toHaveValue("linked")
  })

  it("follows a link that changes only the text once the field is left", () => {
    open()
    type("P")
    leave()
    act(() => arrive({ q: "Q" }))
    expect(field()).toHaveValue("Q")
  })

  it("keeps the text when the typing itself changes another part", () => {
    open({ view: "hidden" })
    type("P", "Př")
    answer(0)
    expect(field()).toHaveValue("Př")
    answer(1)
    expect(field()).toHaveValue("Př")
  })

  it("keeps the text sent twice, by typing and with another filter", () => {
    open()
    type("P")
    fireEvent.click(screen.getByRole("button", { name: "Mine" }))
    answer(1)
    expect(field()).toHaveValue("P")
  })

  it("clears at once, also when the address never had the text", () => {
    open()
    type("P")
    fireEvent.click(screen.getByRole("button", { name: "Clear" }))
    expect(field()).toHaveValue("")
    answer(1)
    expect(field()).toHaveValue("")
  })

  it("takes over a change that came during the typing once the field is left", () => {
    open()
    type("P")
    answer(0)
    act(() => arrive({ q: "Q" }))
    expect(field()).toHaveValue("P")
    leave()
    expect(field()).toHaveValue("Q")
  })

  it("keeps the last text when the field is left before its answer", () => {
    open()
    type("P")
    leave()
    expect(field()).toHaveValue("P")
    answer(0)
    expect(field()).toHaveValue("P")
  })

  it("takes the address bar's text when the answer never comes", () => {
    open()
    type("P")
    // Another navigation replaced the answer to P.
    bar = "Q"
    act(() => arrive({ q: "Q" }))
    leave()
    expect(field()).toHaveValue("P")
    pass(999)
    expect(field()).toHaveValue("P")
    pass(1)
    expect(field()).toHaveValue("Q")
  })

  it("keeps the text when a slow answer comes within that moment", () => {
    open()
    type("P")
    leave()
    pass(900)
    answer(0)
    bar = "P"
    pass(1000)
    expect(field()).toHaveValue("P")
  })

  it.each([
    ["a new focus", () => act(() => field().focus())],
    ["new typing", () => { act(() => field().focus()); type("Pr") }],
  ])("%s stops the wait", (_name, again) => {
    open()
    type("P")
    leave()
    pass(500)
    again()
    const text = (field() as HTMLInputElement).value
    pass(5000)
    expect(field()).toHaveValue(text)
  })

  it("stops the wait when the field goes away", () => {
    open()
    type("P")
    leave()
    expect(vi.getTimerCount()).toBeGreaterThan(0)
    cleanup()
    expect(vi.getTimerCount()).toBe(0)
  })
})
