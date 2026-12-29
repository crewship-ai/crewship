/**
 * Copy for non-secure contexts (HTTP dev hosts) and refused clipboard
 * permission: a hidden textarea and the deprecated but still supported
 * document.execCommand("copy"). True only when the browser says the copy
 * happened — a "Copied" over a clipboard that still holds the old value is
 * the one outcome this must not produce.
 */
export function legacyCopy(text: string): boolean {
  if (typeof document === "undefined") return false
  const ta = document.createElement("textarea")
  ta.value = text
  ta.setAttribute("readonly", "")
  ta.setAttribute("aria-hidden", "true")
  ta.className = "fixed -top-[1000px] left-0 opacity-0"
  // An open dialog sends focus back into itself, and the browser then copies nothing yet reports
  // success. So the text goes inside the dialog, and only a field that kept focus counts.
  const before = document.activeElement instanceof HTMLElement ? document.activeElement : null
  const host = before?.closest('[role="dialog"], [role="alertdialog"]') ?? document.body
  try {
    host.appendChild(ta)
    ta.focus({ preventScroll: true })
    ta.select()
    ta.setSelectionRange(0, text.length)
    return document.activeElement === ta && document.execCommand("copy") === true
  } catch {
    return false
  } finally {
    ta.remove()
    before?.focus({ preventScroll: true })
  }
}

/** Copies `text`. Resolves true only once the copy is confirmed. A page served over plain http has
 *  no clipboard API, except on localhost, and copies the old way. */
export async function copyToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && typeof navigator.clipboard?.writeText === "function") {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch { /* Refused: the old way may still be allowed. */ }
  }
  return legacyCopy(text)
}

/** `navigator.clipboard.writeText` for the whole app, over plain http too: rejects when nothing was copied. */
export async function writeClipboard(text: string): Promise<void> {
  if (!await copyToClipboard(text)) throw new Error("clipboard_unavailable")
}
