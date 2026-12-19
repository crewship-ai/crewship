import { uploadLimitBytes } from "@/lib/upload-limit"
import { apiFetch } from "@/lib/api-fetch"

import { fileRequestError, FileRequestError, networkFileError, tooLargeFileError, fileErrorMessage } from "./errors"
import { crewContentPath, DROP_REFUSAL_TEXT, fileDropRefusal, joinContentPath } from "./paths"

/**
 * Uploads one file into a crew folder through `PUT /api/v1/crews/{id}/files/save`.
 *
 * `folderKey` is the folder's STORAGE KEY as a listing returned it
 * (`<crewId>/<slug>/…` or `crews/<crewId>/shared/…`); it is turned into the
 * content-route path here, so the request carries the crew id exactly once.
 * The server decides on every request; nothing here grants anything.
 */
export async function uploadCrewFile({ workspaceId, crewId, folderKey, file, name, onConflict = "overwrite", etag }: {
  workspaceId: string
  crewId: string
  folderKey: string
  file: File
  /** Save under this name instead of the file's own ("Keep both"). */
  name?: string
  /**
   * "overwrite" replaces whatever is there (the routes' historic answer);
   * "ask" refuses a taken name with {@link UploadConflict}; "replace" replaces
   * only the version `etag` names (412 otherwise) and is refused without one.
   */
  onConflict?: "overwrite" | "ask" | "replace"
  etag?: string
}): Promise<UploadResult> {
  const folder = crewContentPath(crewId, folderKey)
  if (folder === null) throw new FileRequestError(400, DROP_REFUSAL_TEXT.outside, null)
  const target = name ?? file.name
  const refusal = fileDropRefusal(crewId, folderKey, target)
  if (refusal) throw new FileRequestError(400, DROP_REFUSAL_TEXT[refusal], null)
  if (file.size > uploadLimitBytes(target)) throw tooLargeFileError(target, file.size)
  const path = joinContentPath(folder, target)
  const headers: Record<string, string> = { "Content-Type": file.type || "application/octet-stream" }
  if (onConflict === "ask") headers["If-None-Match"] = "*"
  if (onConflict === "replace") {
    // Replace is bound to the version the person saw. Without one (a folder
    // holds the name, or the server sent none) there is nothing to bind it to.
    if (!etag) throw new FileRequestError(409, `${target} can't be replaced here: something other than a file has this name. Keep both or skip it.`, null)
    headers["If-Match"] = etag
  }
  let response: Response
  try {
    response = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files/save?workspace_id=${encodeURIComponent(workspaceId)}&path=${encodeURIComponent(path)}`, {
      method: "PUT", headers, body: file,
    })
  } catch (error) {
    throw networkFileError(error)
  }
  if (response.status === 409 && onConflict === "ask") {
    const body: unknown = await response.clone().json().catch(() => null)
    const record = body && typeof body === "object" ? body as Record<string, unknown> : {}
    if (record.error === "name_taken") throw new UploadConflict(target, typeof record.etag === "string" ? record.etag : undefined)
  }
  if (!response.ok) throw await fileRequestError(response)
  // "staged": accepted while the crew is idle; the agent sees it when the crew runtime next starts.
  const body: unknown = await response.json().catch(() => null)
  return body && typeof body === "object" && (body as { status?: unknown }).status === "staged" ? "staged" : "saved"
}

/** The name is taken in the target folder: the person chooses Replace, Keep both or Skip. */
export class UploadConflict extends Error {
  readonly fileName: string
  readonly etag?: string
  constructor(fileName: string, etag?: string) {
    super(`${fileName} already exists here.`)
    this.name = "UploadConflict"
    this.fileName = fileName
    this.etag = etag
  }
}

/** What the server did with an accepted file: stored it, or holds it until the idle crew next starts. */
export type UploadResult = "saved" | "staged"

/** What a multi-file upload did, per file, so a retry sends only what failed. */
export interface UploadOutcome {
  succeeded: File[]
  /** Of `succeeded`, the files that wait for the crew runtime (the crew was idle). */
  staged: File[]
  failed: { file: File; message: string; status: number }[]
}

/** Uploads every file, never stopping at the first refusal. */
export async function uploadCrewFiles(args: { workspaceId: string; crewId: string; folderKey: string; files: File[] }): Promise<UploadOutcome> {
  const results = await Promise.allSettled(args.files.map(file => uploadCrewFile({ ...args, file })))
  const outcome: UploadOutcome = { succeeded: [], staged: [], failed: [] }
  results.forEach((result, index) => {
    const file = args.files[index]
    if (result.status === "fulfilled") {
      outcome.succeeded.push(file)
      if (result.value === "staged") outcome.staged.push(file)
    }
    else outcome.failed.push({ file, message: fileErrorMessage(result.reason), status: result.reason instanceof FileRequestError ? result.reason.status : 0 })
  })
  return outcome
}
