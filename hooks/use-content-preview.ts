"use client"

import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api-fetch"

/** The top left corner of a Sheet, as text ready to show. */
export interface SheetPreview { sheet: string; rows: string[][] }
export type ContentPreview =
  | { state: "ready"; sheet: SheetPreview }
  | { state: "pending"; retryAfterMs: number }
  /** Nothing to draw: this kind has no preview, or the file could not be read. */
  | { state: "none" }

/** A preview still being made after this many answers is left for the next visit. */
const MAX_ANSWERS = 10

/** Anything the client does not know how to draw is "none", never an error the reader sees. */
export function parseContentPreview(value: unknown): ContentPreview {
  const answer = value && typeof value === "object" ? value as Record<string, unknown> : {}
  if (answer.state === "pending") {
    const wait = typeof answer.retry_after_ms === "number" ? answer.retry_after_ms : 2000
    return { state: "pending", retryAfterMs: Math.min(Math.max(wait, 1000), 30_000) }
  }
  const body = answer.body && typeof answer.body === "object" ? answer.body as Record<string, unknown> : {}
  if (answer.state !== "ready" || answer.kind !== "sheet" || !Array.isArray(body.rows) || body.rows.length === 0) return { state: "none" }
  if (!body.rows.every(row => Array.isArray(row) && row.every(cell => typeof cell === "string"))) return { state: "none" }
  return { state: "ready", sheet: { sheet: typeof body.sheet === "string" ? body.sheet : "", rows: body.rows as string[][] } }
}

/**
 * The prepared preview of one Page. The server checks access on every request
 * and picks the version this reader sees. `revision` is anything that changes
 * when the content does; it only makes the client ask again.
 */
export function useContentPreview(workspaceId: string, pageRef: string, revision?: string) {
  return useQuery({
    queryKey: ["content-preview", workspaceId, pageRef, revision ?? ""],
    queryFn: async ({ signal }): Promise<ContentPreview> => {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(pageRef)}/preview?${new URLSearchParams({ workspace_id: workspaceId })}`, { signal })
      if (!response.ok) throw new Error(`preview: ${response.status}`)
      return parseContentPreview(await response.json())
    },
    retry: false,
    // Nothing of a preview outlives the cards that show it.
    gcTime: 0,
    refetchInterval: query => {
      const answer = query.state.data
      if (query.state.status === "error" || answer?.state !== "pending" || query.state.dataUpdateCount >= MAX_ANSWERS) return false
      return answer.retryAfterMs
    },
    refetchIntervalInBackground: false,
  })
}
