import { useSyncExternalStore } from "react"
import type { V5PanelTab } from "./types"
import { V5_PANEL_TABS } from "./types"

/**
 * Panel keys (P10), matched on the physical key (`event.code`), never on the character: ⌥1 types "¡" on a Mac and
 * AltGr is Ctrl+Alt on Windows, so a press with Ctrl is never ours. ⌘B stays with the app sidebar; the panel toggle
 * is ⌥0 (README, "Shortcuts").
 */
export const V5_PANEL_SHORTCUTS = {
  tabs: { artifacts: "Alt+1", work: "Alt+2", memory: "Alt+3", files: "Alt+4" } as Record<V5PanelTab, string>,
  toggle: "Alt+0",
} as const

export function isApple(): boolean {
  if (typeof navigator === "undefined") return false
  return /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent || "")
}

const noSubscribe = () => () => {}

/**
 * isApple() for render: false on the server and during hydration, the real answer after it, so a tooltip
 * never differs between the server's HTML and the first client render.
 */
export function useIsApple(): boolean {
  return useSyncExternalStore(noSubscribe, isApple, () => false)
}

/** How a shortcut is printed in a tooltip. */
export function shortcutLabel(target: V5PanelTab | "toggle", apple = isApple()): string {
  const key = target === "toggle" ? "0" : String(V5_PANEL_TABS.indexOf(target) + 1)
  return apple ? `⌥${key}` : `Alt+${key}`
}

export type V5PanelShortcut = { kind: "tab"; tab: V5PanelTab } | { kind: "toggle" }

type KeyLike = Pick<KeyboardEvent, "code" | "altKey" | "ctrlKey" | "metaKey" | "shiftKey" | "defaultPrevented">

/** The panel action of a key press, or null. Pure, so the rules are testable without a DOM. */
export function v5PanelShortcut(event: KeyLike): V5PanelShortcut | null {
  if (event.defaultPrevented || !event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return null
  const match = /^Digit([0-4])$/.exec(event.code)
  if (!match) return null
  const n = Number(match[1])
  return n === 0 ? { kind: "toggle" } : { kind: "tab", tab: V5_PANEL_TABS[n - 1] }
}

/** Where the panel keys stay with the element: an open document (Sheet cells, editors), rich text and dialogs. */
export function shortcutBelongsElsewhere(target: EventTarget | null): boolean {
  const element = typeof Element !== "undefined" && target instanceof Element ? target : null
  if (element?.closest("[data-v5-document-host], [contenteditable=''], [contenteditable='true']")) return true
  return Boolean(document.querySelector("[role=dialog][data-state=open], [role=alertdialog][data-state=open]"))
}

/**
 * Where the ⌥ digit keys also stay with the element: anything that takes text (the composer, inputs, rich text).
 * ⌥ plus a digit types a character on many layouts (⌥2 is "@" and ⌥3 "#" on a Spanish Mac), so while typing the
 * keypress is the person's, never the panel's.
 */
export function panelKeysBelongElsewhere(target: EventTarget | null): boolean {
  const element = typeof Element !== "undefined" && target instanceof Element ? target : null
  if (element?.closest("input, textarea, select, [contenteditable]:not([contenteditable='false']), [role=textbox], [role=combobox]")) return true
  return shortcutBelongsElsewhere(target)
}
