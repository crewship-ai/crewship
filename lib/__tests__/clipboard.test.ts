import { afterEach, expect, it, vi } from "vitest"
import { copyToClipboard, legacyCopy, writeClipboard } from "../clipboard"

afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); delete (document as unknown as Record<string, unknown>).execCommand })
const exec = (result: boolean | "throws") => {
  const fn = vi.fn(() => { if (result === "throws") throw new Error("blocked"); return result })
  Object.defineProperty(document, "execCommand", { configurable: true, value: fn })
  return fn
}

it("answers true only after the clipboard accepted the text", async () => {
  vi.stubGlobal("isSecureContext", true)
  let accept!: () => void
  vi.spyOn(navigator.clipboard, "writeText").mockReturnValue(new Promise<void>(resolve => { accept = resolve }))
  let settled: boolean | undefined
  const copying = copyToClipboard("hello").then(ok => { settled = ok })
  await Promise.resolve()
  expect(settled).toBeUndefined()
  accept(); await copying
  expect(settled).toBe(true)
})
it("falls back to the legacy copy when the clipboard refuses, and reports its real result", async () => {
  vi.stubGlobal("isSecureContext", true)
  vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(new Error("denied"))
  exec(true)
  expect(await copyToClipboard("hello")).toBe(true)
  exec(false)
  expect(await copyToClipboard("hello")).toBe(false)
  exec("throws")
  expect(await copyToClipboard("hello")).toBe(false)
  expect(document.querySelector("textarea")).toBeNull()
})
it("uses the legacy copy outside a secure context", async () => {
  vi.stubGlobal("navigator", { ...navigator, clipboard: undefined })
  const fn = exec(true)
  expect(await copyToClipboard("hello")).toBe(true)
  expect(fn).toHaveBeenCalledWith("copy")
})

// The shared dialog returns focus to itself the moment it leaves. The browser then copied an empty
// selection and answered true: "Copied" over a clipboard that still held the old value.
it("copies from inside an open dialog that keeps focus to itself", async () => {
  vi.stubGlobal("navigator", { ...navigator, clipboard: undefined })
  document.body.innerHTML = '<div role="dialog"><button>Copy</button></div>'
  const dialog = document.querySelector("[role=dialog]")!, button = document.querySelector("button")!
  const trap = (event: Event) => { if (!dialog.contains(event.target as Node)) button.focus() }
  document.addEventListener("focusin", trap)
  let copied = ""
  Object.defineProperty(document, "execCommand", { configurable: true, value: () => {
    copied = (document.activeElement as HTMLTextAreaElement).value; return true
  } })
  try {
    button.focus()
    expect(await copyToClipboard("hello")).toBe(true)
    expect(copied).toBe("hello")
    expect(document.activeElement).toBe(button)
    expect(document.querySelector("textarea")).toBeNull()
  } finally { document.removeEventListener("focusin", trap); document.body.innerHTML = "" }
})
it("does not claim a copy when the field could not keep focus", async () => {
  vi.stubGlobal("navigator", { ...navigator, clipboard: undefined })
  document.body.innerHTML = "<button>Copy</button>"
  const button = document.querySelector("button")!, steal = () => button.focus()
  exec(true)
  const focus = vi.spyOn(HTMLTextAreaElement.prototype, "focus").mockImplementation(steal)
  try { expect(await copyToClipboard("hello")).toBe(false) } finally { focus.mockRestore(); document.body.innerHTML = "" }
})
it("rejects a write that copied nothing, so no caller says Copied", async () => {
  vi.stubGlobal("navigator", { ...navigator, clipboard: undefined })
  exec(true)
  await expect(writeClipboard("hello")).resolves.toBeUndefined()
  exec(false)
  await expect(writeClipboard("hello")).rejects.toThrow("clipboard_unavailable")
})

it("leaves no field with the copied text behind when the browser refuses to focus it", () => {
  const focus = vi.spyOn(HTMLTextAreaElement.prototype, "focus").mockImplementation(() => { throw new Error("refused") })
  try {
    expect(legacyCopy("secret")).toBe(false)
    expect(document.querySelector("textarea")).toBeNull()
  } finally { focus.mockRestore() }
})
