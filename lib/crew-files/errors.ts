/**
 * Why a file request failed, in words a person can act on.
 *
 * The crew file routes answer with two error envelopes — `{ "error": "…" }`
 * from most handlers and RFC 7807 `{ "title", "detail" }` from the body cap —
 * and sometimes with no JSON at all (a proxy, a crashed daemon). A bare
 * "HTTP 403" tells nobody what to do next, so every failure goes through
 * {@link fileRequestError}, which keeps the server's own sentence and adds the
 * next step for the status.
 */

/**
 * The largest body one PUT may carry: the API's global body cap
 * (`maxAPIBodyBytes` in internal/api/middleware.go). A file above it is
 * refused before any byte is sent.
 */
export const MAX_SINGLE_UPLOAD_BYTES = 16 * 1024 * 1024

export class FileRequestError extends Error {
  /** HTTP status, or 0 when the request never got an answer. */
  readonly status: number
  /** The server's own sentence, when it sent one. */
  readonly serverMessage: string | null

  constructor(status: number, message: string, serverMessage: string | null) {
    super(message)
    this.name = "FileRequestError"
    this.status = status
    this.serverMessage = serverMessage
  }
}

/** The server's sentence from either error envelope, or null. */
export function serverErrorText(body: string): string | null {
  const text = body.trim()
  if (!text) return null
  try {
    const data: unknown = JSON.parse(text)
    if (data && typeof data === "object") {
      const record = data as Record<string, unknown>
      // A machine code ("name_taken") with a sentence beside it: the sentence.
      if (typeof record.error === "string" && /^[a-z_]+$/.test(record.error) && typeof record.detail === "string" && record.detail.trim()) return record.detail.trim()
      for (const field of ["error", "detail", "title", "message"]) {
        const value = record[field]
        if (typeof value === "string" && value.trim()) return value.trim()
      }
    }
    return null
  } catch {
    // Plain text (http.Error) is a sentence too; an HTML error page is not.
    if (text.startsWith("<")) return null
    return text.length > 200 ? `${text.slice(0, 200)}…` : text
  }
}

function sentence(text: string): string {
  const trimmed = text.trim()
  if (!trimmed) return trimmed
  const capital = trimmed[0].toUpperCase() + trimmed.slice(1)
  return /[.!?…]$/.test(capital) ? capital : `${capital}.`
}

/** Whether the failed request read files or changed them; the next step differs. */
export type FileRequestKind = "read" | "write"

/** The next step for a status, independent of what the server said. */
function nextStep(status: number, kind: FileRequestKind = "write"): string {
  switch (status) {
    case 400: return kind === "write" ? "Pick a folder in the agent’s home or in Crew shared and try again." : "Refresh the list and try again."
    case 401: return "Sign in again and retry."
    case 403: return kind === "write" ? "Ask a crew manager or a workspace admin for write access." : "Ask a crew manager to add you to the crew."
    case 404: return "The folder may have been moved or deleted. Refresh the list and try again."
    case 409: return "Something with that name is in the way. Rename the file and try again."
    case 412: return "The file changed since you opened it. Refresh and try again."
    case 413: return `One upload can be at most ${formatLimit(MAX_SINGLE_UPLOAD_BYTES)}. Split the file or compress it.`
    case 507: return "The server is out of space. Free some space or ask an admin."
    default:
      return status >= 500 ? "The server had a problem. Try again in a moment." : "Try again."
  }
}

function fallbackReason(status: number, kind: FileRequestKind): string {
  switch (status) {
    case 400: return "The server refused this location"
    case 401: return "Your session has ended"
    case 403: return kind === "write" ? "You don’t have permission to change files here" : "You don’t have access to these files"
    case 404: return "That location no longer exists"
    case 409: return "That name is already taken"
    case 412: return "The file was changed by someone else"
    case 413: return "The file is too large"
    default: return `The server answered HTTP ${status}`
  }
}

/** One readable error for a failed response, reading its body once. */
export async function fileRequestError(response: Response, kind: FileRequestKind = "write"): Promise<FileRequestError> {
  let server: string | null = null
  try {
    server = serverErrorText(await response.text())
  } catch {
    server = null
  }
  // The body cap answers "Request body too large", which says less than the fallback.
  // A 409 has several causes (a name in the way, a file only the running
  // crew runtime may overwrite); the server's own sentence already says which
  // and what to do, so a generic "rename it" would send the person wrong.
  if (response.status === 409 && server) return new FileRequestError(409, sentence(server), server)
  const reason = response.status === 413 || !server ? fallbackReason(response.status, kind) : server
  return new FileRequestError(response.status, `${sentence(reason)} ${nextStep(response.status, kind)}`, server)
}

/** The error for a request that got no answer at all (offline, DNS, CORS, aborted). */
export function networkFileError(cause: unknown): FileRequestError {
  const detail = cause instanceof Error && cause.message ? ` (${cause.message})` : ""
  return new FileRequestError(0, `Couldn’t reach the server${detail}. Check your connection and try again.`, null)
}

/** The error for a file refused before sending because it exceeds the single-request cap. */
export function tooLargeFileError(name: string, size: number): FileRequestError {
  return new FileRequestError(413, `${name} is ${formatLimit(size)}. ${nextStep(413)}`, null)
}

/** Message of whatever a file request threw. */
export function fileErrorMessage(error: unknown): string {
  if (error instanceof Error) return error.message
  return String(error)
}

function formatLimit(bytes: number): string {
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024 / 1024).toFixed(1).replace(/\.0$/, "")} GiB`
  if (bytes >= 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1).replace(/\.0$/, "")} MiB`
  if (bytes >= 1024) return `${Math.round(bytes / 1024)} KiB`
  return `${bytes} B`
}
