"use client"

import { createContext, useContext, useLayoutEffect, useSyncExternalStore } from "react"

/**
 * The chat document the person has open beside the chat (P1b). A send carries
 * it as `metadata.open_document` so the agent knows what "this", "the table"
 * or "row 12" refer to. It is a claim the server checks (same chat, a file the
 * person may read, the version exists) and it never lets the agent change the
 * document: that still needs "Allow agent edits".
 *
 * Any view that shows a chat document reports it with `useReportOpenDocument`
 * — the Sheet side panel and the Files document view — and the chat's send
 * reads it with `withOpenDocument`. Keyed by chat id, so a document of another
 * chat never rides along.
 */
export type OpenDocumentView = "editing" | "viewing"

export type OpenDocument = {
  /** The chat attachment the document is. */
  attachment_id?: string
  /** The chat's Craft document of it, when the view knows only the page (the Sheet side panel). */
  page_id?: string
  /** The version the person sees; left out for the latest. */
  version?: number
  /** xlsx, docx, dxf, figcraft, pdf… A hint; the server derives the format itself. */
  format?: string
  view: OpenDocumentView
}

export const DocumentOnScreen = createContext(true)
/** Set by a place that can hide what it shows: called while an editor that must stay drawn is open there. */
export const KeepDrawn = createContext<(() => () => void) | null>(null)
/** Opacity of an editor that stays drawn out of sight: nothing of it shows, yet it is not zero. Chrome gives a frame that
 *  is fully transparent, or covered by something opaque, about one picture a second, and the editor takes what was typed
 *  picture by picture: a hidden Sheet would need minutes to save fast typing. So it is also never placed behind the page. */
export const UNSEEN_OPACITY = 0.001
/** For a live editor: it saves only while the browser draws it. A preview does not need this and is hidden as usual. */
export function useKeepDrawn() {
  const keep = useContext(KeepDrawn)
  useLayoutEffect(() => keep?.(), [keep])
}
export const RememberDocument = createContext<((chat: string, doc: OpenDocument, name: string) => void) | null>(null)

export const OPEN_DOCUMENT_METADATA_KEY = "open_document"

type Entry = { token: symbol; doc: OpenDocument }
// Per chat, in the order the views reported; the latest one is the open document.
const reported = new Map<string, Entry[]>()
const listeners = new Set<() => void>()
const changed = () => { for (const l of [...listeners]) l() }

const ID = /^[A-Za-z0-9_-]{1,64}$/

/** An editor's version ("7" or 7) as a whole number, or undefined. */
export function versionNumber(version: string | number | null | undefined): number | undefined {
  const n = typeof version === "string" && /^[1-9][0-9]{0,14}$/.test(version) ? Number(version) : version
  return typeof n === "number" && Number.isSafeInteger(n) && n >= 1 ? n : undefined
}

/** The document as it may be sent, or null when nothing identifies it. */
export function openDocumentPayload(doc: OpenDocument | null | undefined): OpenDocument | null {
  if (!doc) return null
  const out: OpenDocument = { view: doc.view === "editing" ? "editing" : "viewing" }
  if (doc.attachment_id && ID.test(doc.attachment_id)) out.attachment_id = doc.attachment_id
  if (doc.page_id && ID.test(doc.page_id)) out.page_id = doc.page_id
  if (!out.attachment_id && !out.page_id) return null
  if (typeof doc.version === "number" && Number.isSafeInteger(doc.version) && doc.version >= 1) out.version = doc.version
  if (doc.format && /^[a-z0-9]{1,12}$/.test(doc.format)) out.format = doc.format
  return out
}

/** Reports `doc` open beside chat `chatId` until the returned release is called. */
export function reportOpenDocument(chatId: string, doc: OpenDocument): () => void {
  const payload = openDocumentPayload(doc)
  if (!chatId || !payload) return () => {}
  const entry: Entry = { token: Symbol("open-document"), doc: payload }
  reported.set(chatId, [...(reported.get(chatId) ?? []), entry])
  changed()
  return () => {
    const rest = (reported.get(chatId) ?? []).filter(e => e.token !== entry.token)
    if (rest.length) reported.set(chatId, rest)
    else reported.delete(chatId)
    changed()
  }
}

/** The document open beside chat `chatId` now, if any. */
export function currentOpenDocument(chatId: string | null | undefined): OpenDocument | null {
  if (!chatId) return null
  const entries = reported.get(chatId)
  return entries?.length ? entries[entries.length - 1].doc : null
}

/**
 * `metadata` with the document open beside chat `chatId`, for a send. A send
 * that already names one keeps its own; with nothing open the metadata is
 * returned as it was (undefined stays undefined).
 */
export function withOpenDocument(chatId: string | null | undefined, metadata?: Record<string, unknown>): Record<string, unknown> | undefined {
  const doc = currentOpenDocument(chatId)
  if (!doc || (metadata && OPEN_DOCUMENT_METADATA_KEY in metadata)) return metadata
  return { ...metadata, [OPEN_DOCUMENT_METADATA_KEY]: doc }
}

/** Whether send metadata holds anything besides the open document (which alone keeps a send queueable). */
export function hasSendMetadata(metadata: Record<string, unknown> | undefined): boolean {
  if (!metadata) return false
  return Object.keys(metadata).some(key => key !== OPEN_DOCUMENT_METADATA_KEY)
}

/**
 * Reports `doc` as open beside chat `chatId` while the calling view shows it.
 * Pass null while nothing is shown (hidden, still opening, closed).
 */
export function useReportOpenDocument(chatId: string | null | undefined, doc: OpenDocument | null, name?: string) {
  const visible = useContext(DocumentOnScreen)
  const remember = useContext(RememberDocument)
  const key = chatId && visible ? JSON.stringify(openDocumentPayload(doc)) : "null"
  useLayoutEffect(() => {
    if (!chatId || key === "null") return
    const payload = JSON.parse(key) as OpenDocument
    if (name) remember?.(chatId, payload, name)
    return reportOpenDocument(chatId, payload)
  }, [chatId, key, name, remember])
}

/** The document open beside chat `chatId`, kept current as views report and release it. */
export function useCurrentOpenDocument(chatId: string | null | undefined): OpenDocument | null {
  const key = useSyncExternalStore(
    (cb) => { listeners.add(cb); return () => { listeners.delete(cb) } },
    () => JSON.stringify(currentOpenDocument(chatId)),
    () => "null",
  )
  return JSON.parse(key) as OpenDocument | null
}

/** Test seam: forget every report. */
export function resetOpenDocumentsForTest() {
  reported.clear()
  changed()
}
