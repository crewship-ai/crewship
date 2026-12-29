"use client"

import { useEffect } from "react"

/**
 * The on-screen keyboard on a phone (phone pilot, MOBIL-DOPORUCENI 2a §5).
 * Mounted once by the app shell while the phone layout is on.
 *
 *  - `data-typing` on <html> while a text field has focus: globals.css hides
 *    the bottom tab bar then and zeroes --mobile-tab-bar-h, so the bar never
 *    sits between the field and the keyboard.
 *  - `--keyboard-inset`: how much of the layout viewport the keyboard covers
 *    (visualViewport), so the page, the bottom sheets, the save bars and the
 *    toasts end above it. What got shorter may have scrolled the field out of
 *    sight, so the field with focus is brought back.
 *  - A press that takes focus from a field (Save in the save bar) keeps
 *    `data-typing` until it ends: dropping it on pointerdown brought the tab
 *    bar back and moved the button before the click landed.
 */
export function PhoneKeyboard() {
  useEffect(() => {
    const root = document.documentElement
    const typing = (el: EventTarget | null) => {
      if (!(el instanceof HTMLElement)) return false
      if (el.isContentEditable) return true
      if (el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) return true
      if (el instanceof HTMLInputElement) {
        return !["checkbox", "radio", "range", "color", "button", "submit", "reset", "file", "image", "hidden"].includes(el.type)
      }
      return false
    }
    const sync = () => {
      if (typing(document.activeElement)) root.dataset.typing = ""
      else delete root.dataset.typing
    }
    let pressing = false
    const onFocusIn = (e: FocusEvent) => {
      if (typing(e.target)) root.dataset.typing = ""
      else if (!pressing) delete root.dataset.typing
    }
    // Focus may move nowhere (a tap on the page): check once it settled.
    const onFocusOut = () => { if (!pressing) window.setTimeout(sync, 0) }
    const onPressStart = () => { pressing = true }
    // The click follows pointerup in the same task, so the timeout runs after it.
    const onPressEnd = () => {
      if (!pressing) return
      pressing = false
      window.setTimeout(sync, 0)
    }
    document.addEventListener("focusin", onFocusIn)
    document.addEventListener("focusout", onFocusOut)
    document.addEventListener("pointerdown", onPressStart, true)
    document.addEventListener("pointerup", onPressEnd, true)
    document.addEventListener("pointercancel", onPressEnd, true)
    sync()

    const vv = window.visualViewport
    const inset = () => {
      const covered = vv ? Math.max(0, Math.round(window.innerHeight - vv.height - vv.offsetTop)) : 0
      root.style.setProperty("--keyboard-inset", `${covered}px`)
    }
    const onResize = () => {
      inset()
      const field = document.activeElement
      if (field instanceof HTMLInputElement || field instanceof HTMLTextAreaElement) field.scrollIntoView?.({ block: "nearest" })
    }
    inset()
    vv?.addEventListener("resize", onResize)
    vv?.addEventListener("scroll", inset)
    return () => {
      document.removeEventListener("focusin", onFocusIn)
      document.removeEventListener("focusout", onFocusOut)
      document.removeEventListener("pointerdown", onPressStart, true)
      document.removeEventListener("pointerup", onPressEnd, true)
      document.removeEventListener("pointercancel", onPressEnd, true)
      vv?.removeEventListener("resize", onResize)
      vv?.removeEventListener("scroll", inset)
      delete root.dataset.typing
      root.style.removeProperty("--keyboard-inset")
    }
  }, [])
  return null
}
