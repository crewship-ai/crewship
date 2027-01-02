import { uploadLimitBytes } from "./upload-limit"

/** Limits and the single upload queue behind every attachment entry point
 *  (picker, paste, drop, camera, retry). CH-18. */

export interface AttachmentLimits {
  maxCount: number
  maxBytes: number
  fileLimit?: (name: string) => number
}

/** Chat upload size matches the server. Count applies to the composer queue. */
export const PROVISIONAL_ATTACHMENT_LIMITS: AttachmentLimits = {
  maxCount: 10,
  fileLimit: uploadLimitBytes,
  get maxBytes() { return uploadLimitBytes() },
}

/** Clipboard text, if any (text/plain). */
export function textFromClipboard(data: Pick<DataTransfer, "getData"> | null | undefined): string {
  try {
    return data?.getData?.("text/plain") ?? ""
  } catch {
    return ""
  }
}

export type AttachmentRefusal = "too_large" | "empty" | "too_many"

export interface RejectedFile {
  file: File
  reason: AttachmentRefusal
}

export interface BatchValidation {
  accepted: File[]
  rejected: RejectedFile[]
}

/** Validate a batch against the limits. `existingCount` is the number of
 *  attachments already in the composer that still count (everything except
 *  cancelled ones). Files are taken in order until the count limit is hit. */
export function validateAttachmentBatch(
  existingCount: number,
  files: File[],
  limits: AttachmentLimits = PROVISIONAL_ATTACHMENT_LIMITS,
): BatchValidation {
  const accepted: File[] = []
  const rejected: RejectedFile[] = []
  for (const file of files) {
    if (file.size === 0) rejected.push({ file, reason: "empty" })
    else if (file.size > (limits.fileLimit?.(file.name) ?? limits.maxBytes)) rejected.push({ file, reason: "too_large" })
    else if (existingCount + accepted.length >= limits.maxCount) rejected.push({ file, reason: "too_many" })
    else accepted.push(file)
  }
  return { accepted, rejected }
}

export function refusalMessage(
  name: string,
  reason: AttachmentRefusal,
  limits: AttachmentLimits = PROVISIONAL_ATTACHMENT_LIMITS,
): string {
  switch (reason) {
    case "too_large":
      return `${name} exceeds ${Math.round((limits.fileLimit?.(name) ?? limits.maxBytes) / 1024 / 1024)} MiB`
    case "empty":
      return `${name} is empty`
    case "too_many":
      return `${name} was not attached — at most ${limits.maxCount} files per message`
  }
}

/** Files from a clipboard payload, deduplicated by identity. Text-only pastes
 *  return an empty list so the caller leaves normal paste alone. */
export function filesFromClipboard(data: Pick<DataTransfer, "files" | "items"> | null | undefined): File[] {
  if (!data) return []
  const out: File[] = []
  for (const f of Array.from(data.files ?? [])) out.push(f)
  if (out.length === 0) {
    for (const item of Array.from(data.items ?? [])) {
      if (item.kind === "file") {
        const f = item.getAsFile()
        if (f) out.push(f)
      }
    }
  }
  return out
}

/** One serial queue: uploads run one at a time in the order they were queued,
 *  whichever control produced them. Each enqueue gets a token; a task whose id
 *  was cancelled or re-enqueued before it started is stale and never runs, so
 *  cancel-then-retry uploads exactly once. `onIdle` fires when the last task
 *  finishes so the owner can drop the queue. */
export function createUploadQueue(onIdle?: () => void) {
  let tail: Promise<void> = Promise.resolve()
  let seq = 0
  let pending = 0
  const current = new Map<string, number>()
  return {
    enqueue(id: string, run: () => Promise<void>): Promise<void> {
      const token = ++seq
      current.set(id, token)
      pending++
      const next = tail.then(async () => {
        try {
          if (current.get(id) !== token) return
          try {
            await run()
          } catch {
            // A task reports its own failure; the queue must keep draining.
          }
        } finally {
          if (current.get(id) === token) current.delete(id)
          if (--pending === 0) onIdle?.()
        }
      })
      tail = next
      return next
    },
    /** Invalidate a queued id so it is skipped if it has not started. */
    cancel(id: string) {
      current.delete(id)
    },
    /** Invalidate everything not yet started (identity change, logout, unmount). */
    cancelAll() {
      current.clear()
    },
    size: () => current.size,
  }
}

/** Why an answered upload was refused, when that is more exact than its status class. */
export type UploadRefusal =
  | "crew_members_only"
  | "agent_without_crew"
  | "not_workspace_member"
  | "no_permission"
  | "not_found"
  | "not_crewship"
  | "proxy_too_large"

/** Reads the status and the machine code of an answer, never its text.
 *  `json` is false when the answer was not JSON, so not Crewship's own. */
export function uploadAnswerRefusal(status: number, json: boolean, code?: unknown): UploadRefusal | undefined {
  if (status === 429) return undefined
  if (!json) return status === 413 ? "proxy_too_large" : "not_crewship"
  if (code === "crew_members_only" || code === "agent_without_crew" || code === "not_workspace_member") return code
  if (status === 403) return "no_permission"
  if (status === 404) return "not_found"
  return undefined
}

/** A short, sanitized reason class for a failed upload, from the closed set the
 *  client already classifies into. Never the server's own words, which can name
 *  a path or echo a driver error. Safe to show and to announce. */
export function uploadFailureLabel(reason: string | undefined, name?: string): string {
  switch (reason) {
    case "too_large": return `too large (file limit ${uploadLimitBytes(name) / 1048576} MiB)`
    case "unsupported_type": return "type not allowed"
    case "empty": return "empty file"
    case "too_many": return "too many files"
    case "rate_limited": return "too many requests"
    case "crew_members_only": return "you can't share files with this crew"
    case "agent_without_crew": return "this agent isn't in a crew, so it can't read files; add it to a crew first"
    case "not_workspace_member": return "you're not a member of this workspace"
    case "no_permission": return "your role or access doesn't allow attaching files"
    case "not_found": return "conversation not found, or you don't have access to it"
    case "not_crewship": return "the answer didn't come from Crewship; sign in again or check your proxy"
    case "proxy_too_large": return "too large for the proxy in front of Crewship"
    case "http_error": return "server refused"
    case "network": return "network problem"
    default: return "could not be completed"
  }
}
