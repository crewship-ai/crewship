/**
 * The slash palette's shortcut labels under v5. The panel binds ⌥0 (toggle)
 * and ⌥1–⌥4 (tabs); ⌘B belongs to the app sidebar and editor bold, and the
 * old rail's ⌘1–⌘3 are not mounted (v5/panel/README.md).
 */
export const V5_PALETTE_SHORTCUTS: Record<string, string> = {
  "toggle-drawer": "⌥0",
  "open-artifacts": "⌥1",
}

/** The model-retry line's input (B3 `model_retry`), drawn by V5ModelRetry. */
export type { ModelRetryInfo } from "./states/v5-run-states"
