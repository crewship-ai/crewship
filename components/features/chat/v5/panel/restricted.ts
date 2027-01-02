import type { V5ExecutionProfile } from "./types"

/** P13: only a trusted chat has the side panel, as today. */
export function v5PanelAvailable(profile: V5ExecutionProfile): boolean {
  return profile === "trusted"
}

/**
 * What the thread does when an attachment, document or crew file would open in the panel (V15, P13).
 * A restricted chat has no panel: the thread shows the item as unavailable with the reason and offers the download.
 */
export type V5OpenInPanel =
  | { mode: "panel" }
  | { mode: "unavailable"; reason: string; download: boolean }
  | { mode: "checking"; reason: string }

export const V5_RESTRICTED_OPEN_REASON = "This chat has no side panel. Use Output files to download files from this conversation."
export const V5_CHECKING_OPEN_REASON = "Checking conversation access…"

export function v5OpenInPanel(profile: V5ExecutionProfile): V5OpenInPanel {
  if (profile === "trusted") return { mode: "panel" }
  if (profile === "pending") return { mode: "checking", reason: V5_CHECKING_OPEN_REASON }
  return { mode: "unavailable", reason: V5_RESTRICTED_OPEN_REASON, download: true }
}
