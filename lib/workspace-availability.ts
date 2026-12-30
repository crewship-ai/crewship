import { serverRequestTarget } from "./server-origin"
import { observeServer } from "./server-back"

/** Client availability fence, never a substitute for server authorization. */
let workspaceId: string | null = null
let sessionId: string | null = null
let sessionEpoch = 0
let available = true
let epoch = 0
const pending = new Map<AbortController, number>()

export class WorkspaceUnavailableError extends Error {
  readonly code = "WORKSPACE_UNAVAILABLE"
  constructor() { super("The selected workspace is unavailable. Retry or choose a workspace."); this.name = "WorkspaceUnavailableError" }
}
function advance() {
  epoch++
  for (const controller of pending.keys()) controller.abort()
  pending.clear()
}
let onRefused: (() => void) | null = null
/** The workspace store reads its membership again when the server says the person is not in the workspace. */
export function onWorkspaceRefused(check: () => void) { onRefused = check }
/** The server's code for "not a member", unlike a 403 about a role or one item. */
const NOT_MEMBER = "not_workspace_member"
/** Looks at a refusal without using up the caller's body or making the caller wait. */
export function noticeWorkspaceRefusal(response: Response, captured: number | null) {
  if (response.status !== 403 || captured === null) return
  const session = sessionEpoch
  void (async () => {
    const body = await response.clone().json() as { code?: unknown } | null
    if (body?.code === NOT_MEMBER && session === sessionEpoch) onRefused?.()
  })().catch(() => { /* no readable reason: an ordinary refusal */ })
}
export function setWorkspaceRequestSession(id: string | null) {
  if (sessionId === id) return
  sessionId = id
  sessionEpoch++
  available = id === null
  advance()
}
/** Names the session this page was opened under. All tabs share the cookies, so after a sign-in in another tab a
 *  request from here would run as that person; the server refuses one whose tag is not the cookie's session.
 *  Only requests to this page's own origin carry it. One to a server at another address goes out without, and that
 *  server runs it under whichever session its cookie holds. */
export const SESSION_TAG_HEADER = "X-Crewship-Session"
let sessionTag: string | null = null
export class SessionChangedError extends Error {
  readonly code = "SESSION_CHANGED"
  constructor() { super("Another session began in this browser. Nothing was sent under it."); this.name = "SessionChangedError" }
}
let onSessionChanged: (() => void) | null = null
/** The auth provider asks who is signed in when the server refuses this page's session. Returns the release. */
export function onRequestSessionChanged(check: () => void) {
  onSessionChanged = check
  return () => { if (onSessionChanged === check) onSessionChanged = null }
}
const settledWaiters = new Set<() => void>()
/** Waits, after a refusal, until the page knows who is signed in. */
export function sessionQuestionSettled(): Promise<void> { return new Promise(resolve => { settledWaiters.add(resolve) }) }
export function settleSessionQuestion() { for (const wake of settledWaiters) wake(); settledWaiters.clear() }
/** The tag and the epoch change in one step, so no request pairs one session's epoch with another's tag. */
export function setRequestSessionTag(human: string | null, tag: string | null) {
  if (sessionTag === tag) return
  const known = sessionTag !== null
  sessionTag = tag
  sessionEpoch++
  // The screens of the person before are still there until they are redrawn.
  if (sessionId !== null && sessionId !== human) available = false
  if (known) advance()
}
export function requestSessionTag(): string | null { return sessionTag }
/** Adds the tag once. A repeated request keeps the tag it began with. */
export function withSessionTag(input: RequestInfo | URL, init?: RequestInit): RequestInit | undefined {
  if (sessionTag === null) return init
  const raw = typeof input === "string" ? input : input instanceof URL ? input.href : input.url
  const here = typeof location === "undefined" ? "http://workspace.invalid" : location.origin
  const url = new URL(raw, here)
  if (url.origin !== here || !url.pathname.startsWith("/api/")) return init
  const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined))
  if (headers.has("Authorization") || headers.has(SESSION_TAG_HEADER)) return init
  headers.set(SESSION_TAG_HEADER, sessionTag)
  return { ...init, headers }
}
/** True for the server's refusal of the page's session, never for an ordinary conflict. */
export function isSessionChanged(response: Response): boolean {
  return response.status === 409 && response.headers?.get?.(SESSION_TAG_HEADER) === "changed"
}
/** Reports that refusal once per session: a late one about the session before changes nothing. */
export function reportSessionChanged(sent: string | null) { if (sent !== null && sent === sessionTag) onSessionChanged?.() }
function acceptedSession(response: Response, init?: RequestInit): Response {
  if (!isSessionChanged(response)) return response
  void response.body?.cancel().catch(() => {})
  reportSessionChanged(new Headers(init?.headers).get(SESSION_TAG_HEADER))
  throw new SessionChangedError()
}
/** Changes with every sign-in, sign-out and change of account in this page. */
export function requestSessionEpoch(): number { return sessionEpoch }
export function setWorkspaceRequestAvailability(id: string | null, ready: boolean) {
  if (workspaceId === id && available === ready) return
  workspaceId = id
  available = ready
  advance()
}
function independent(input: RequestInfo | URL, init?: RequestInit) {
  const raw = typeof input === "string" ? input : input instanceof URL ? input.href : input.url
  const url = new URL(raw, "http://workspace.invalid")
  const path = url.pathname
  // Explicit workspace requests remain fenced, even from account/admin screens.
  if (url.searchParams.has("workspace_id")) return false
  if (path.startsWith("/api/v1/admin/") || path === "/api/v1/users/me" || path.startsWith("/api/v1/users/me/") || path.startsWith("/api/v1/me/")) return true
  const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase()
  if (!path.startsWith("/api/")) return true
  if (method === "GET" && path === "/api/v1/workspaces") return true
  const self: Record<string, readonly string[]> = {
    "/api/auth/csrf": ["GET"], "/api/auth/session": ["GET"],
    "/api/auth/callback/credentials": ["POST"], "/api/auth/signout": ["POST"],
    "/api/auth/signin/withdraw": ["POST"],
    "/api/auth/token/refresh": ["POST"], "/api/v1/auth/config": ["GET"],
    "/api/v1/auth/invitation/accept": ["POST"],
    "/api/v1/auth/sessions": ["GET"], "/api/v1/auth/cli-tokens": ["GET", "POST"],
    "/api/v1/users/me": ["GET", "PATCH", "PUT"], "/api/v1/users/me/password": ["POST"],
  }
  return self[path]?.includes(method) === true
    || method === "POST" && /^\/api\/v1\/auth\/sessions\/[^/]+\/revoke$/.test(path)
    || method === "DELETE" && /^\/api\/v1\/auth\/cli-tokens\/[^/]+$/.test(path)
}
export function captureWorkspaceRequest(input: RequestInfo | URL, init?: RequestInit): number | null {
  if (independent(input, init)) return null
  if (!available) throw new WorkspaceUnavailableError()
  return epoch
}
export function assertWorkspaceRequest(captured: number | null) {
  if (captured !== null && (captured !== epoch || !available)) throw new WorkspaceUnavailableError()
}

function track(controller: AbortController) {
  pending.set(controller, (pending.get(controller) ?? 0) + 1)
  let done = false
  return () => {
    if (done) return
    done = true
    const remaining = (pending.get(controller) ?? 1) - 1
    if (remaining > 0) pending.set(controller, remaining)
    else pending.delete(controller)
  }
}
function fencedResponse(response: Response, captured: number, abort: AbortController): Response {
  let body: ReadableStream<Uint8Array> | null | undefined
  return new Proxy(response, {get(target, property) {
    const value = Reflect.get(target, property, target)
    if (property === "clone") return () => {
      assertWorkspaceRequest(captured)
      return fencedResponse(target.clone(), captured, abort)
    }
    if (property === "body" && value) {
      assertWorkspaceRequest(captured)
      if (body === undefined) {
        const reader = (value as ReadableStream<Uint8Array>).getReader()
        const finish = track(abort)
        body = new ReadableStream<Uint8Array>({
          async pull(output) {
            try {
              assertWorkspaceRequest(captured)
              const next = await reader.read()
              assertWorkspaceRequest(captured)
              if (next.done) { finish(); output.close() }
              else output.enqueue(next.value)
            } catch (error) {
              finish()
              void reader.cancel().catch(() => {})
              try { assertWorkspaceRequest(captured) } catch (unavailable) { error = unavailable }
              output.error(error)
            }
          },
          async cancel(reason) { try { await reader.cancel(reason) } finally { finish() } },
        }, {highWaterMark:0})
      }
      return body
    }
    if (["json", "text", "blob", "arrayBuffer", "formData"].includes(String(property)) && typeof value === "function") {
      return async (...args: unknown[]) => {
        assertWorkspaceRequest(captured)
        const finish = track(abort)
        try {
          const result = await value.apply(target, args)
          assertWorkspaceRequest(captured)
          return result
        } catch (error) { assertWorkspaceRequest(captured); throw error }
        finally { finish() }
      }
    }
    return typeof value === "function" ? value.bind(target) : value
  }})
}

/** Fence dispatch, clones, active streams and late body parsing. A request
 * already admitted by the server cannot be undone by this client boundary. */
export async function workspaceFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const target = serverRequestTarget(input)
  const captured = captureWorkspaceRequest(target, init)
  init = withSessionTag(target, init)
  const callerSignal = init?.signal ?? (input instanceof Request ? input.signal : undefined)
  if (captured === null) return acceptedSession(await observeServer(() => fetch(target, init), callerSignal), init)
  const controller = new AbortController()
  const signal = callerSignal ? AbortSignal.any([controller.signal, callerSignal]) : controller.signal
  const finish = track(controller)
  try {
    const response = acceptedSession(await observeServer(() => fetch(target, {...init, signal}), signal), init)
    assertWorkspaceRequest(captured)
    return fencedResponse(response, captured, controller)
  } catch (error) { assertWorkspaceRequest(captured); throw error }
  finally { finish() }
}
