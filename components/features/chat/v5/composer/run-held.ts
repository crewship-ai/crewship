"use client"

import { createContext } from "react"

/** Why the agent cannot run in this chat right now (the run preflight), or null when it can. */
export type V5RunHeld = "missing_credential" | "budget_reached" | null

/**
 * Provided by the v5 surface from the run preflight, so the queue above the
 * composer does not promise a run "after <agent> finishes" while nothing can
 * start (owner, 3 Dec).
 */
export const V5RunHeldContext = createContext<V5RunHeld>(null)

/** "Can't run · no model credential": the list row's and agent card's words for a held run. */
export function runHeldText(held: Exclude<V5RunHeld, null>): string {
  return held === "budget_reached" ? "Can't run · budget reached" : "Can't run · no model credential"
}
