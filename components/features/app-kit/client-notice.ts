"use client"

import type { DashboardDocument } from "@/lib/pages/artifact-dashboard"
import { useAppKit } from "./context"

/** What a client will see of the row after this person has added photos; said before they do. */
export function useClientNotice(collection: string, row: DashboardDocument): "seen" | "kept" | undefined {
  const { source: { data } } = useAppKit()
  const of = data.state === "ready" ? data.collections.get(collection) : undefined
  // A row that never had a photo has not been held back.
  if (of?.can_show_photos) return row.photos_shown === false ? undefined : "seen"
  return row.photos_shown ?? of?.has_clients ? "kept" : undefined
}
