"use client"

import { useQuery, useQueryClient } from "@tanstack/react-query"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { parseDashboardCollection, type DashboardCollection } from "@/lib/pages/artifact-dashboard"
import type { ArtifactFile } from "@/components/features/chat/artifact-context/projects/types"

/** The top left corner of a Sheet, as text ready to show. */
export interface SheetPreview { sheet: string; rows: string[][] }
/** The page an App opens on, its stylesheets and its pictures (base64). Markup as data: only the viewer's sandbox draws it. */
export interface AppPagePreview { entrypoint: string; files: ArtifactFile[]; images: { path: string; media_type: string; content: string; /** The original's size, when this is a smaller copy. */ width?: number; height?: number }[]; /** The rows of an App made of blocks. */ data?: DashboardCollection[] }
/** One page of a document as a small picture (base64). */
export interface PicturePreview { kind: "word" | "pdf" | "cad" | "fig" | "presentation"; src: string }
type DrawnPreview =
  | { state: "ready"; sheet: SheetPreview }
  | { state: "ready"; page: AppPagePreview }
  | { state: "ready"; picture: PicturePreview }
export type ContentPreview =
  | DrawnPreview
  | { state: "pending"; retryAfterMs: number; /** What the document looked like before; for an opening only. */ last?: DrawnPreview; /** The earlier version `last` is of. */ lastVersion?: string }
  /** Nothing to draw: this kind has no preview, or the file could not be read. */
  | { state: "none"; /** What the server found instead of an App, when the catalog could not tell. */ kind?: "slides" }

/** A preview still being made after this many answers shows the icon, and is asked for at a slower pace. */
const QUICK_ANSWERS = 10
const SLOW_MS = 30_000
/** An opening waits for its picture only until the editor is ready, so it asks sooner. */
const OPENING_MS = 500
/** How often a card on the screen confirms that its reader may still see it. */
const RECHECK_MS = 60_000
/** An App's page can weigh megabytes, so it is confirmed less often; a change of access still asks at once. */
const RECHECK_PAGE_MS = 5 * RECHECK_MS
/** The first pause after a failed request. */
const RETRY_MS = 5000

const PICTURE = /^image\/(?:png|jpeg|gif|webp)$/
const PICTURE_KINDS = ["word", "pdf", "cad", "fig", "presentation"] as const
const BASE64 = /^[A-Za-z0-9+/]*={0,2}$/

function parseAppPage(body: Record<string, unknown>): AppPagePreview | null {
  const strings = (value: unknown): value is { path: string; media_type: string; content: string } => {
    const entry = value && typeof value === "object" ? value as Record<string, unknown> : {}
    return typeof entry.path === "string" && typeof entry.media_type === "string" && typeof entry.content === "string"
  }
  const { entrypoint, files, images = [] } = body
  if (typeof entrypoint !== "string" || !Array.isArray(files) || !files.every(strings) || !Array.isArray(images) || !images.every(strings)) return null
  const feeds = Array.isArray(body.data) ? body.data.map(feed => parseDashboardCollection({ ...feed, code_version: 1 }, feed?.collection, 1)) : []
  if (!feeds.every(feed => feed !== null)) return null
  return { entrypoint, files, data: feeds, images: images.filter(image => PICTURE.test(image.media_type) && BASE64.test(image.content)) }
}

/** Anything the client does not know how to draw is "none", never an error the reader sees. */
export function parseContentPreview(value: unknown): ContentPreview {
  const answer = value && typeof value === "object" ? value as Record<string, unknown> : {}
  if (answer.state === "pending") {
    const wait = typeof answer.retry_after_ms === "number" ? answer.retry_after_ms : 2000
    const { version, body } = answer.kind !== "pdf" && answer.last && typeof answer.last === "object" ? answer.last as Record<string, unknown> : {}
    const before = typeof version === "string" && version && body ? parseContentPreview({ state: "ready", kind: answer.kind, body }) : undefined
    return { state: "pending", retryAfterMs: Math.min(Math.max(wait, 1000), 30_000), ...(typeof version === "string" && { lastVersion: version }), ...(before?.state === "ready" && { last: before }) }
  }
  const body = answer.body && typeof answer.body === "object" ? answer.body as Record<string, unknown> : {}
  if (answer.kind === "slides") return { state: "none", kind: "slides" }
  if (answer.state === "ready" && answer.kind === "app") {
    const page = parseAppPage(body)
    return page ? { state: "ready", page } : { state: "none" }
  }
  const drawn = PICTURE_KINDS.find(kind => kind === answer.kind)
  if (answer.state === "ready" && drawn) {
    const { media_type, content } = body
    return media_type === "image/jpeg" && typeof content === "string" && content !== "" && BASE64.test(content)
      ? { state: "ready", picture: { kind: drawn, src: `data:image/jpeg;base64,${content}` } }
      : { state: "none" }
  }
  if (answer.state !== "ready" || answer.kind !== "sheet" || !Array.isArray(body.rows) || body.rows.length === 0) return { state: "none" }
  if (!body.rows.every(row => Array.isArray(row) && row.every(cell => typeof cell === "string"))) return { state: "none" }
  return { state: "ready", sheet: { sheet: typeof body.sheet === "string" ? body.sheet : "", rows: body.rows as string[][] } }
}

/** An answer with what names its content, for asking whether it changed. */
type Held = ContentPreview & { answers: number; tag: string | null }

/** The server refused: this reader may not see the Page, or no longer. */
class PreviewRefused extends Error {}

/**
 * The prepared preview of one Page, for a card that is on the screen. The
 * server checks access on every request and picks the version this reader sees,
 * so the card keeps asking: when the server says access may have changed, after
 * a reconnect, on return to the tab and once a minute. `revision` is anything
 * that changes when the content does; it only makes the client ask again.
 * Returns undefined until the first answer.
 *
 * `opening` names one opening of a document by one person. Such a preview is
 * shared with no card and no other opening, so it shows only what the server
 * answered to this one, and a change of access hides it until the next answer.
 * While the preview of a new version is still being made, it gets the last known
 * look instead.
 */
export function useContentPreview(workspaceId: string, pageRef: string, revision?: string, opening?: string): ContentPreview | undefined {
  const client = useQueryClient()
  const queryKey = ["content-preview", workspaceId, pageRef, revision ?? "", ...(opening === undefined ? [] : [opening])]
  const query = useQuery({
    queryKey,
    queryFn: async ({ client, queryKey, signal }): Promise<Held> => {
      const before = client.getQueryData<Held>(queryKey)
      const held = before?.state === "pending" && before.last ? before.lastVersion : undefined
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(pageRef)}/preview?${new URLSearchParams({ workspace_id: workspaceId, ...(opening !== undefined && { last: "1" }), ...(held && { held }) })}`, { signal, ...(before?.tag && { headers: { "If-None-Match": before.tag } }) })
      if ([401, 403, 404].includes(response.status)) throw new PreviewRefused()
      // Access was checked again and the content on screen is still the right one.
      if (response.status === 304 && before) return before
      if (!response.ok) throw new Error(`preview: ${response.status}`)
      const answer = parseContentPreview(await response.json())
      // The look before is kept only while each answer names that version again; it is not sent twice.
      if (answer.state === "pending" && !answer.last && held !== undefined && answer.lastVersion === held && before?.state === "pending") answer.last = before.last
      return { ...answer, tag: response.headers.get("ETag"), answers: answer.state === "pending" && before?.state === "pending" ? before.answers + 1 : 1 }
    },
    retry: false,
    // Nothing of a preview outlives the cards that show it, and a new card
    // never relies on what an earlier one was told.
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: "always",
    refetchInterval: ({ state }) => {
      if (state.status === "error") return state.error instanceof PreviewRefused ? false : state.errorUpdateCount > 1 ? RECHECK_MS : RETRY_MS
      if (state.data?.state === "ready") return "page" in state.data ? RECHECK_PAGE_MS : RECHECK_MS
      if (state.data?.state !== "pending") return false
      if (opening !== undefined) return state.data.answers < QUICK_ANSWERS ? OPENING_MS : state.data.retryAfterMs
      return state.data.answers < QUICK_ANSWERS ? state.data.retryAfterMs : Math.max(SLOW_MS, state.data.retryAfterMs)
    },
    refetchIntervalInBackground: false,
  })
  const { refetch } = query
  // A reset also ends a request that was sent before the change.
  const again = () => void (opening === undefined ? refetch() : client.resetQueries({ queryKey, exact: true }))
  useRealtimeEventSafe("page.access_recheck", event => {
    // No page: check everything. A card that knows only the slug cannot tell.
    const id = event.payload.page_id
    if (id === undefined || !pageRef.startsWith("@") || pageRef === `@${id}`) again()
  })
  useRealtimeEventSafe("realtime.reconnected", again)
  // An error is "none" too, so earlier content does not stay on the screen.
  const none = query.isError || query.data?.state === "pending" && query.data.answers >= QUICK_ANSWERS && !query.data.last
  return none ? { state: "none" } : query.data
}
