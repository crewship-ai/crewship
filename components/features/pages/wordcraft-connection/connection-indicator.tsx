"use client"

import { useSyncExternalStore } from "react"
import type { WordCraftConnectionMonitor, WordCraftConnectionState } from "./connection-monitor"

export function wordCraftConnectionLabel(state: WordCraftConnectionState): string {
  if (state.phase === "disconnected") return state.hasUnconfirmedDraft ? "Disconnected · Unsaved, draft text preserved" : "Disconnected · Save status unconfirmed"
  if (state.phase === "connecting") return state.hasUnconfirmedDraft ? "Connecting · Unsaved, draft text preserved" : "Connecting · Save status unconfirmed"
  if (state.hasUnconfirmedDraft) return "Unsaved · draft text preserved"
  if (state.serverSaveState === "saved") return "Saved"
  return state.serverSaveState === "saving" ? "Saving…" : "Save status unconfirmed"
}

/** Opt-in status line for the command editor. Render beside the mounted editor;
 * a disconnected state must never become a conditional editor mount. */
export function WordCraftConnectionIndicator({ monitor }: { monitor: WordCraftConnectionMonitor }) {
  const state = useSyncExternalStore(monitor.subscribe, monitor.getSnapshot, monitor.getSnapshot)
  return <span role="status" aria-live="polite" className="text-sm" data-wordcraft-connection={state.phase} data-wordcraft-revision={state.revision ?? undefined}>
    {wordCraftConnectionLabel(state)}
  </span>
}
