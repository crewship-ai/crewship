import { apiFetch } from "@/lib/api-fetch"
import { nativeExportFilename } from "@/lib/mooring/native-document-client"

/** The Word document as a .docx: the last saved version, written by the server. */
export interface WordDownload {
  blob: Blob
  filename: string
  version: string
  /** What the import of the original file left out (X-Craft-Import-Loss), so this file doesn't have it either. */
  loss: string[]
}
export type WordDownloadReason = "forbidden" | "not_found" | "too_large" | "busy" | "preparing" | "failed"
export class WordDownloadError extends Error {
  constructor(readonly reason: WordDownloadReason) { super(`word_download_${reason}`) }
}

const REASON: Record<number, WordDownloadReason> = { 401: "forbidden", 403: "forbidden", 404: "not_found", 413: "too_large", 503: "busy" }

async function refused(response: Response): Promise<WordDownloadError> {
  const reason = REASON[response.status] ?? "failed"
  if (reason !== "busy") return new WordDownloadError(reason)
  const body: unknown = await response.json().catch(() => null)
  return new WordDownloadError(body && typeof body === "object" && (body as { code?: unknown }).code === "craft_engine_preparing" ? "preparing" : reason)
}

/**
 * Asks the server for the document over a session of its own: it takes no edit lease and doesn't touch the
 * session of an open editor. The server decides who may have the file.
 */
export async function downloadWord({ workspaceId, pageId, signal }: { workspaceId: string; pageId: string; signal: AbortSignal }): Promise<WordDownload> {
  const query = new URLSearchParams({ workspace_id: workspaceId })
  const page = encodeURIComponent(`@${pageId}`)
  const admission = await apiFetch(`/api/v1/pages/${page}/craft/sessions?${query}`, { method: "POST", cache: "no-store", redirect: "error", signal, headers: { "Content-Type": "application/json" }, body: "{}" })
  if (!admission.ok) throw await refused(admission)
  const session = (await admission.json() as { session_token?: unknown } | null)?.session_token
  if (typeof session !== "string" || !/^[a-f0-9]{64}$/.test(session)) throw new WordDownloadError("failed")
  const response = await apiFetch(`/api/v1/pages/${page}/craft/document/export.docx?${query}`, { cache: "no-store", redirect: "error", signal, headers: { "X-Craft-Session": session } })
  if (!response.ok) throw await refused(response)
  const version = response.headers.get("X-Craft-Version") ?? ""
  if (!/^[1-9]\d{0,17}$/.test(version)) throw new WordDownloadError("failed")
  // The Sheet's reader makes the name safe and ends it in .xlsx; the rest of it is the page's.
  const named = nativeExportFilename(response.headers.get("Content-Disposition")).replace(/\.xlsx$/i, "")
  return {
    blob: await response.blob(),
    filename: /.\.docx$/i.test(named) ? named : "Document.docx",
    version,
    loss: (response.headers.get("X-Craft-Import-Loss") ?? "").split(",").map(kind => kind.trim()).filter(Boolean),
  }
}

/** Hands the file to the browser. */
export function saveWordDownload(file: WordDownload): void {
  const url = URL.createObjectURL(file.blob)
  const link = document.createElement("a")
  link.href = url
  link.download = file.filename
  link.click()
  setTimeout(() => URL.revokeObjectURL(url), 0)
}

export const WORD_DOWNLOAD_PREPARING = "Preparing the .docx… a long document can take a minute."

/** What was downloaded, and what is not in it. `unsaved`: the editor holds text the server doesn't have yet. */
export function wordDownloadedText({ version, loss }: Pick<WordDownload, "version" | "loss">, unsaved = false): string {
  const said = [`Downloaded version ${version} as .docx.`]
  if (unsaved) said.push("It is the last saved version. Your unsaved changes are not in it.")
  if (loss.includes("table-changes")) said.push("Tracked changes that insert, delete or merge table rows or cells are not in this file. They were left out when the original file was opened here; the rows and cells are there.")
  if (loss.includes("extension")) said.push("Extension markup from the original file is not in this file. It was left out when the file was opened here.")
  if (loss.includes("unchecked")) said.push("We couldn't check the whole original file for tracked changes to table rows or cells. If it had any, this file doesn't have them.")
  // A kind this page doesn't know is still a loss.
  if (loss.some(kind => !["table-changes", "extension", "unchecked"].includes(kind))) said.push("This file may be missing something the original file had.")
  return said.join(" ")
}

export function wordDownloadRefusal(cause: unknown): string {
  switch (cause instanceof WordDownloadError ? cause.reason : undefined) {
    case "forbidden": return "You can no longer read this document, so it cannot be downloaded."
    case "too_large": return "This document is too large to download as .docx."
    case "busy": return "The server is preparing other downloads. Try again in a moment."
    case "preparing": return "Word is still starting on the server. Try again in a moment."
    case "not_found": return "This document is no longer available to download."
    default: return "The document could not be downloaded. The document itself did not change."
  }
}
