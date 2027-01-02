import { observeUploadLimit } from "../upload-limit"
import { getAuthMode, getBearerToken, withServerBase } from "../server-base"
import { assertWorkspaceRequest, captureWorkspaceRequest, isSessionChanged, reportSessionChanged, requestSessionTag, SESSION_TAG_HEADER, SessionChangedError } from "../workspace-availability"

export interface NativeUploadInit {
  method: "POST"
  headers: Record<string, string>
  body: string | Blob | Uint8Array
  signal: AbortSignal
}
export type NativeUpload = (path: string, init: NativeUploadInit, progress: (sent: number, total: number) => void) => Promise<Response>

const bodySize = (body: NativeUploadInit["body"]) => typeof body === "string" ? new TextEncoder().encode(body).byteLength : body instanceof Blob ? body.size : body.byteLength

/**
 * One native save request, sent so that its upload progress can be seen (fetch() does not report it):
 * a slow uplink then extends the save while its bytes keep moving instead of ending it at a guess (D4).
 * Same request as apiFetch with skipRefresh: same-origin /api/ path, the server base, the session cookie or
 * bearer token, the workspace fence. A redirect fails the request (the body would have gone elsewhere),
 * as fetch's `redirect: "error"` does for every other native mutation.
 */
export const uploadWithProgress: NativeUpload = (path, init, progress) => {
  if (!path.startsWith("/api/") || path.startsWith("//")) return Promise.reject(new Error("native_upload_refused"))
  let captured: number | null
  try { captured = captureWorkspaceRequest(path, { method: init.method }) } catch (error) { return Promise.reject(error) }
  const target = withServerBase(path)
  const total = bodySize(init.body)
  return new Promise<Response>((resolve, reject) => {
    if (init.signal.aborted) { reject(new DOMException("The operation was aborted.", "AbortError")); return }
    const xhr = new XMLHttpRequest()
    const abort = () => xhr.abort()
    const settle = () => init.signal.removeEventListener("abort", abort)
    xhr.open(init.method, target, true)
    xhr.responseType = "arraybuffer"
    const bearer = getAuthMode() === "bearer"
    xhr.withCredentials = !bearer
    for (const [name, value] of Object.entries(init.headers)) xhr.setRequestHeader(name, value)
    const token = bearer ? getBearerToken() : null
    // As withSessionTag: a server at another address gets no tag.
    const tag = bearer || new URL(target, location.href).origin !== location.origin ? null : requestSessionTag()
    if (tag) xhr.setRequestHeader(SESSION_TAG_HEADER, tag)
    if (token && !Object.keys(init.headers).some(name => name.toLowerCase() === "authorization")) xhr.setRequestHeader("Authorization", `Bearer ${token}`)
    // Progress observers cannot change the request.
    const report = (sent: number) => { try { progress(sent, total) } catch { /* ignored */ } }
    xhr.upload.onprogress = event => report(Math.min(event.loaded, total))
    xhr.upload.onload = () => report(total)
    xhr.onload = () => {
      settle()
      try {
        assertWorkspaceRequest(captured)
        const base = typeof location === "undefined" ? "http://localhost/" : location.href
        if (xhr.responseURL && new URL(xhr.responseURL, base).href !== new URL(target, base).href) throw new TypeError("native_upload_redirected")
        const headers = new Headers()
        for (const line of xhr.getAllResponseHeaders().split(/\r?\n/)) {
          const at = line.indexOf(":")
          if (at > 0) headers.append(line.slice(0, at).trim(), line.slice(at + 1).trim())
        }
        const empty = xhr.status === 204 || xhr.status === 205 || xhr.status === 304
        const response = new Response(empty ? null : xhr.response as ArrayBuffer | null, { status: xhr.status, statusText: xhr.statusText, headers })
        if (isSessionChanged(response)) { reportSessionChanged(tag); throw new SessionChangedError() }
        observeUploadLimit(response)
        resolve(response)
      } catch (error) { reject(error) }
    }
    xhr.onerror = () => { settle(); reject(new TypeError("Failed to fetch")) }
    xhr.ontimeout = xhr.onerror
    xhr.onabort = () => { settle(); reject(new DOMException("The operation was aborted.", "AbortError")) }
    init.signal.addEventListener("abort", abort, { once: true })
    xhr.send(init.body as XMLHttpRequestBodyInit)
  })
}
