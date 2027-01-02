import type { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { apiFetch } from "@/lib/api-fetch"
import { releaseInitializedLease } from "@/lib/mooring/native-document-client"

/** The Craft application a chat file opens in, and whether the server can open that kind of file in it yet. */
export type ChatCraftApp = { id: "gridcraft" | "wordcraft" | "pdfcraft" | "cadcraft" | "figcraft" | "deckcraft"; label: string; opens: boolean }

export function chatCraftApp(name: string): ChatCraftApp | null {
  const ext = name.includes(".") ? name.split(".").pop()!.toLowerCase() : ""
  if (ext === "xlsx" || ext === "xlsm") return { id: "gridcraft", label: "Sheet", opens: true }
  // Sheet keeps workbook files; a CSV has no workbook to open yet.
  if (ext === "csv") return { id: "gridcraft", label: "Sheet", opens: false }
  // Word's own engine converts a .docx or .doc into the Word document on the server.
  if (ext === "docx" || ext === "doc") return { id: "wordcraft", label: "Word", opens: true }
  if (ext === "pdf") return { id: "pdfcraft", label: "PDF", opens: true }
  if (ext === "dxf") return { id: "cadcraft", label: "CAD", opens: true }
  if (ext === "figcraft") return { id: "figcraft", label: "FigCraft", opens: true }
  if (ext === "pptx") return { id: "deckcraft", label: "Presentation", opens: true }
  // The old PowerPoint format and files with macros are not opened.
  if (ext === "ppt" || ext === "pptm") return { id: "deckcraft", label: "Presentation", opens: false }
  return null
}

/** Files the chat's own document viewer opens; a workbook becomes a Sheet, and a PDF has a full preview already. */
export function opensAsChatDocument(name: string): boolean {
  const app = chatCraftApp(name)
  return Boolean(app?.opens && app.id !== "gridcraft" && app.id !== "pdfcraft")
}

/** Whether this person's Craft application for the file is turned on and ready, as far as the page can tell before asking. */
export function craftAppReady(app: ChatCraftApp, availability: ReturnType<typeof useDocumentsAvailability>): boolean | undefined {
  if (availability.isLoading) return undefined
  if (availability.isError) return false
  if (app.id === "gridcraft") return availability.gridcraftWorkbook
  if (app.id === "wordcraft") return availability.wordcraftNative
  return availability.craftFiles[app.id] === true
}

/** Why a chat file shows as a preview instead of in its application, as one quiet line. */
export function chatCraftFallbackReason(app: ChatCraftApp, name: string): string {
  const ext = name.split(".").pop()!.toLowerCase()
  return `${app.label} can’t open .${ext} files yet — showing a preview`
}

export type ChatDocumentOpened = { pageId: string; application: string }
/** `retry`: nothing is wrong with the file, so the person can ask for it again. */
export type ChatDocumentRefused = { reason: string; code?: string; retry?: true }

/** Said while a document waits for the server to have room to make it. */
export const CHAT_DOCUMENT_WAITING = "Several documents are opening. This one will open in a moment."
/** How often a document waiting for room is asked for again before the person decides. */
export const CHAT_DOCUMENT_ROOM_TRIES = 6

/** The server's Retry-After, and up to half as much again: people refused together don't all come back together. */
function roomWait(res: Response): number {
  const seconds = Number(res.headers.get("Retry-After"))
  return (Number.isFinite(seconds) && seconds > 0 ? Math.min(seconds, 30) : 5) * 1000 * (1 + Math.random() / 2)
}

const href = (workspaceId: string, agentId: string, chatId: string, attachmentId: string, suffix = "") =>
  `/api/v1/agents/${encodeURIComponent(agentId)}/chats/${encodeURIComponent(chatId)}/attachments/${encodeURIComponent(attachmentId)}/document${suffix}?workspace_id=${encodeURIComponent(workspaceId)}`

/** The documents this page already opened: the same attachment opens the same document without asking again. */
const opened = new Map<string, ChatDocumentOpened>()

const wait = (ms: number, signal?: AbortSignal) => new Promise<void>((resolve, reject) => {
  if (signal?.aborted) return reject(signal.reason)
  const timer = setTimeout(resolve, ms)
  signal?.addEventListener("abort", () => { clearTimeout(timer); reject(signal.reason) }, { once: true })
})

/**
 * Opens a chat file's own document, making it from the stored file the first
 * time. It belongs to the chat: never listed in Artifacts until it is shared.
 * A document still being made is asked for again a few times, and so is one the
 * server had no room to make: it makes nothing then, and one file never gets two documents.
 */
export async function openChatDocument(args: { workspaceId: string; agentId: string; chatId: string; attachmentId: string; signal?: AbortSignal; retryMs?: number; onWaiting?: () => void; /** Settles once the person has the file in sight. */ inSight?: () => Promise<void> }): Promise<ChatDocumentOpened | ChatDocumentRefused> {
  const key = JSON.stringify([args.workspaceId, args.chatId, args.attachmentId])
  const known = opened.get(key)
  if (known) return known
  let beingMade = 0
  let noRoom = 0
  for (;;) {
    const res = await apiFetch(href(args.workspaceId, args.agentId, args.chatId, args.attachmentId), { method: "POST", signal: args.signal, cache: "no-store" })
    const body: { page_id?: unknown; application?: unknown; application_id?: unknown; code?: unknown; error?: unknown } = await res.json().catch(() => ({}))
    if (res.ok && typeof body.page_id === "string" && body.page_id) {
      const result = { pageId: body.page_id, application: typeof body.application === "string" ? body.application : typeof body.application_id === "string" ? body.application_id : "" }
      // Made just now: the session that published version 1 gives its edit lease back for the editor.
      if (res.status === 201) await releaseInitializedLease({ workspaceId: args.workspaceId, pageId: result.pageId, reply: body }).catch(() => undefined)
      opened.set(key, result)
      return result
    }
    const code = typeof body.code === "string" ? body.code : undefined
    if (code === "preparing" && beingMade++ < 4) { await wait(args.retryMs ?? 1500, args.signal); continue }
    if (code === "artifact_storage_busy") {
      if (noRoom++ >= CHAT_DOCUMENT_ROOM_TRIES) return { code, retry: true, reason: "Several documents are still opening — showing a preview" }
      args.onWaiting?.()
      await wait(roomWait(res), args.signal)
      await args.inSight?.()
      args.signal?.throwIfAborted()
      continue
    }
    const said = typeof body.error === "string" && body.error ? body.error.replace(/\.$/, "") : ""
    return { code, reason: said ? `${said} — showing a preview` : res.status === 404 ? "This file is no longer in the chat" : "The document couldn’t be opened — showing a preview" }
  }
}

/**
 * "Share as artifact": the one action that puts a chat file's document into Artifacts.
 * `confirm` asks the person about a Sheet with formulas Crewship cannot calculate; the
 * error is empty when they decided not to share it.
 */
export async function shareChatDocument(args: { workspaceId: string; agentId: string; chatId: string; attachmentId: string; confirm?: (message: string) => Promise<boolean> }, anyway?: string): Promise<{ pageId: string } | { error: string }> {
  const res = await apiFetch(href(args.workspaceId, args.agentId, args.chatId, args.attachmentId, "/share"), { method: "POST", cache: "no-store",
    ...(anyway ? { headers: { "Content-Type": "application/json" }, body: JSON.stringify({ share_anyway: anyway }) } : {}) })
  const body: { page_id?: unknown; error?: unknown; code?: unknown; version?: unknown } = await res.json().catch(() => ({}))
  if (res.ok && typeof body.page_id === "string") return { pageId: body.page_id }
  // A version saved while the person decided is asked about again.
  if (args.confirm && res.status === 409 && body.code === "share_unconfirmed" && typeof body.error === "string" && typeof body.version === "string" && body.version !== anyway)
    return await args.confirm(body.error) ? shareChatDocument(args, body.version) : { error: "" }
  return { error: typeof body.error === "string" && body.error ? body.error : "It couldn’t be shared as an artifact." }
}

/** Tests only: forget the documents opened so far. */
export function forgetOpenedChatDocuments() { opened.clear() }
