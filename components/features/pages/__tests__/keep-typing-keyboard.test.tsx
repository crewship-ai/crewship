// After Keep editing the document may be locked for a moment yet. The keyboard waits for it instead of going back to the
// link that led to the question, where Enter would press it again.
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest"
import { ConfirmHost, askConfirm } from "@/components/ui/confirm-host"
import { BACK_TO_TYPING_MS, keepTyping, type EditorFocus } from "../ask-editor-to-leave"

vi.mock("@/lib/toast", () => ({ toast: { loading: vi.fn(() => 1), dismiss: vi.fn() } }))

let locked = true
const field = () => screen.getByLabelText("Document"), link = () => screen.getByRole("link", { name: "Artifacts", hidden: true })
const focusEditor = (): EditorFocus => {
  if (locked) return "locked"
  field().focus()
  return document.activeElement === field() ? "document" : "elsewhere"
}
const later = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

const missed = vi.fn()
/** What the editor says of a press: its own place on the page is the left half. */
const keyboard = Object.assign(() => focusEditor(), { meant: (press: MouseEvent) => press.clientX < 500, missed })

/** The link was pressed, the question asked, and answered with Keep editing. */
async function keepsEditing(gone = 150, into: () => EditorFocus = focusEditor) {
  render(<><a href="/artifacts">Artifacts</a><textarea aria-label="Document" /><ConfirmHost /></>)
  link().focus()
  act(() => { void askConfirm({ title: "Leave?", confirmLabel: "Leave anyway", cancelLabel: "Keep editing" }).then(ok => { if (!ok) keepTyping(into) }) })
  await later(20)
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Keep editing" })) })
  await later(gone)
  if (gone) expect(screen.queryByRole("alertdialog")).toBeNull()
}

// One clock for all of them, as in a page: the pause between two questions counts from the last answer.
beforeAll(() => { vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "performance", "Date"] }) })
afterAll(() => { vi.useRealTimers() })
beforeEach(() => { locked = true; missed.mockClear() })
afterEach(async () => { await later(BACK_TO_TYPING_MS + 1_000); cleanup() })

it("is not on the link while the document is locked, and in the document as soon as it is not", async () => {
  await keepsEditing()
  expect(link()).not.toHaveFocus()
  await later(1_000)
  expect(link()).not.toHaveFocus()
  locked = false
  await later(40)
  expect(field()).toHaveFocus()
})
it("does not go to the link either when the document stays locked", async () => {
  await keepsEditing()
  await later(BACK_TO_TYPING_MS + 100)
  expect(document.body).toHaveFocus()
})
it("Enter while waiting does not bring it to the link", async () => {
  await keepsEditing()
  fireEvent.keyDown(document.body, { key: "Enter" })
  expect(link()).not.toHaveFocus()
})
it("Tab goes on from where the person was", async () => {
  await keepsEditing()
  fireEvent.keyDown(document.body, { key: "Tab" })
  expect(link()).toHaveFocus()
})
it("leaves it in a field that got it meanwhile without a click, such as a search opened by a shortcut", async () => {
  await keepsEditing()
  const search = document.createElement("input")
  document.body.append(search)
  try {
    fireEvent.keyDown(document.body, { key: "k", metaKey: true })
    search.focus()
    await later(200)
    locked = false
    await later(BACK_TO_TYPING_MS)
    expect(search).toHaveFocus()
  } finally { search.remove() }
})
it("goes on when the editor itself takes the keyboard into its frame before it can be typed in", async () => {
  render(<iframe title="Editor" />)
  const frame = screen.getByTitle<HTMLIFrameElement>("Editor")
  keepTyping(Object.assign((): EditorFocus => { if (locked) return "locked"; frame.focus(); return document.activeElement === frame ? "document" : "elsewhere" }, { holds: (at: Element) => at === frame }))
  await later(100)
  // Whatever has the keyboard in the editor, such as its hidden text field, the page sees only the frame.
  act(() => { frame.focus() })
  expect(document.activeElement).toBe(frame)
  await later(100)
  act(() => { frame.blur() })
  locked = false
  await later(40)
  expect(document.activeElement).toBe(frame)
})
it("takes it from the field that had it when the person chose to stay, and again when the document loses it at once", async () => {
  render(<><input aria-label="Message" /><textarea aria-label="Document" /></>)
  screen.getByLabelText("Message").focus()
  keepTyping(focusEditor)
  await later(100)
  locked = false
  await later(40)
  expect(field()).toHaveFocus()
  act(() => { field().blur() })
  await later(40)
  expect(field()).toHaveFocus()
})
it("leaves it in the field that had it, once the person came back there", async () => {
  render(<><input aria-label="Message" /><textarea aria-label="Document" /></>)
  const message = screen.getByLabelText("Message"); message.focus()
  keepTyping(focusEditor)
  await later(60); act(() => message.blur()); await later(60); act(() => message.focus()); await later(60)
  locked = false
  await later(1_000)
  expect(message).toHaveFocus()
})
it("another question still gives it back to where it was", async () => {
  await keepsEditing()
  await later(BACK_TO_TYPING_MS + 100)
  link().focus()
  act(() => { void askConfirm({ title: "Delete?", confirmLabel: "Delete", cancelLabel: "No" }) })
  await later(400)
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "No" })) })
  await later(150)
  expect(link()).toHaveFocus()
})

// The question takes about 200 ms to fade out and takes every press until then: one on the document reaches the page.
describe("pressing and typing right after Keep editing", () => {
  const at = { document: 100, chat: 900 }
  /** The page under a question that fades out can't be hit, only what lies over it or the page itself. */
  const press = (clientX: number) => act(() => { fireEvent.pointerDown(document.documentElement, { clientX, clientY: 100 }) })
  const type = (key = "x", target: Element = document.body) => fireEvent.keyDown(target, { key })

  it.each([[0, 0], [0, 800], [0, 3_000], [150, 0], [800, 0], [800, 3_000]])("a press on the document %s ms later keeps the keyboard coming, unlocked after %s ms more", async (pressed, unlocked) => {
    await keepsEditing(0, keyboard)
    await later(pressed); press(at.document)
    await later(unlocked); locked = false
    await later(60)
    expect(field()).toHaveFocus()
  })
  it("a press on the fading question over the document counts as one on the document", async () => {
    await keepsEditing(150, keyboard)
    const fading = document.body.appendChild(document.createElement("div")); fading.dataset.slot = "alert-dialog-overlay"
    try { fireEvent.pointerDown(fading, { clientX: at.document, clientY: 100 }) } finally { fading.remove() }
    locked = false; await later(60)
    expect(field()).toHaveFocus()
  })
  /** Something on the page that a screen reader, a shortcut or the page itself can move the keyboard to. */
  const elsewhere = (html: string) => { const box = document.body.appendChild(document.createElement("div")); box.innerHTML = html; return { box, at: box.querySelector<HTMLElement>("[data-at]")! } }
  it.each([
    ["a button", "<button data-at>Publish</button>"],
    ["a menu", '<div role="menu"><div role="menuitem" tabindex="-1" data-at>Rename</div></div>'],
    ["another question", '<div role="alertdialog" data-state="open"><button data-at>Delete</button></div>'],
    ["a question of the document itself", '<div role="alertdialog"><button data-at>Save again</button></div>'],
  ])("leaves the keyboard on %s that got it without a press, and its keys too", async (_, html) => {
    for (const key of ["Enter", " ", "a"]) for (const seen of [false, true]) {
      locked = true
      await keepsEditing(150, keyboard)
      const { box, at } = elsewhere(html), heard = vi.fn(); at.addEventListener("keydown", heard)
      try {
        act(() => at.focus())
        // Also in the moment before the waiting notices.
        if (seen) await later(60)
        expect(type(key, at), key).toBe(true); expect(heard, key).toHaveBeenCalledOnce()
        locked = false; await later(1_000)
        expect(at).toHaveFocus()
        expect(type(key, document.body), "nor is a key on the page taken any more").toBe(true)
      } finally { box.remove(); cleanup() }
    }
    expect(missed).not.toHaveBeenCalled()
  })
  it("leaves it on a button also when the document had it for a moment", async () => {
    await keepsEditing(150, keyboard)
    locked = false; await later(40); expect(field()).toHaveFocus()
    const { box, at } = elsewhere("<button data-at>Publish</button>")
    try { act(() => at.focus()); await later(1_000); expect(at).toHaveFocus() } finally { box.remove() }
  })
  it("the answered question asked anew keeps its keys", async () => {
    const { box, at } = elsewhere('<div role="alertdialog" data-state="open"><button data-at>Keep editing</button></div>'), question = at.parentElement!
    try {
      act(() => at.focus()); keepTyping(keyboard)
      // Answered, not drawn as closed yet, and then fading out: nobody types into it.
      expect(type("a", at)).toBe(false); await later(40)
      question.dataset.state = "closed"; expect(type("a", at)).toBe(false); await later(40)
      question.dataset.state = "open"; expect(type("Enter", at)).toBe(true)
      locked = false
    } finally { box.remove() }
  })
  it("a press elsewhere ends it", async () => {
    await keepsEditing(150, keyboard)
    press(at.chat); locked = false; await later(1_000)
    expect(field()).not.toHaveFocus()
  })
  it("Enter on the page is meant for the document too", async () => {
    await keepsEditing(150, keyboard)
    type("Enter"); locked = false; await later(600)
    expect(field()).toHaveFocus(); expect(missed).toHaveBeenCalledOnce()
  })
  it.each([0, 800, 3_000])("tells once of what was typed before the document took keys (%s ms)", async wait => {
    await keepsEditing(150, keyboard)
    // It reaches neither a shortcut of the page nor the document.
    const shortcut = vi.fn(); document.addEventListener("keydown", shortcut)
    try {
      expect(type("a")).toBe(false); await later(wait); type("b")
      expect(shortcut).not.toHaveBeenCalled()
      locked = false; await later(800)
    } finally { document.removeEventListener("keydown", shortcut) }
    expect(field()).toHaveFocus(); expect(field()).toHaveValue("")
    expect(missed).toHaveBeenCalledOnce()
    await later(2_000); expect(missed).toHaveBeenCalledOnce()
  })
  it("stops waiting, and tells of what was typed, once the edit access will not come back", async () => {
    let gone = false
    await keepsEditing(150, Object.assign((): EditorFocus => gone ? "gone" : "locked", { missed }))
    type("a"); gone = true; await later(40)
    expect(missed).toHaveBeenCalledOnce()
    expect(type("b")).toBe(true)
  })
  it("tells of it also when the person goes elsewhere before the document took keys", async () => {
    await keepsEditing(150, keyboard)
    type("a"); press(at.chat)
    expect(missed).toHaveBeenCalledOnce()
  })
  it("says nothing of typing into the chat, of a shortcut, or when nobody typed", async () => {
    await keepsEditing(150, keyboard)
    const chat = document.body.appendChild(document.createElement("textarea"))
    try {
      expect(fireEvent.keyDown(document.body, { key: "k", metaKey: true })).toBe(true)
      chat.focus(); type("a", chat); locked = false; await later(1_000)
      expect(chat).toHaveFocus(); expect(missed).not.toHaveBeenCalled()
    } finally { chat.remove() }
  })
})
