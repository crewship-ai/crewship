/**
 * Centralized fetch wrapper for /api/* requests.
 *
 * The legacy app called bare `fetch("/api/v1/...")` from a dozen-plus
 * hooks; each ate 401s differently — some silently set loading=false,
 * one set authError=true with no propagation, most just left the panel
 * empty. With short-lived (15min) access tokens, that means the
 * "spinning forever after backend hiccup" UX bug.
 *
 * apiFetch fixes both layers in one place:
 *   1. On 401 it calls /api/auth/token/refresh exactly once and retries.
 *      Concurrent 401s share a single refresh promise (`refreshInflight`)
 *      so a page-load that fans out 5 requests doesn't burn 5 refresh
 *      rotations.
 *   2. If refresh also returns 401 (refresh token expired or session
 *      revoked), it dispatches an `auth:session-expired` event on
 *      window AND broadcasts the same event over a BroadcastChannel
 *      so every other tab can hard-redirect at once. The AuthProvider
 *      listens for this event and does the redirect.
 *
 * Bodies that are streams or one-shot Request objects can't be safely
 * replayed — those go through a single fetch with no retry, mirroring
 * fetch-with-retry.ts.
 */

import { observeUploadLimit } from "./upload-limit"
import { assertWorkspaceRequest, captureWorkspaceRequest, isSessionChanged, noticeWorkspaceRefusal, reportSessionChanged, requestSessionEpoch, requestSessionTag, SESSION_TAG_HEADER, SessionChangedError, withSessionTag, workspaceFetch } from "./workspace-availability"
import { bodyIsReplayable, inputIsReplayable } from "./fetch-with-retry"
import { getAuthMode, getBearerToken, getServerOrigin, withServerBase } from "./server-base"

const REFRESH_PATH = "/api/auth/token/refresh"
const EVENT_SESSION_EXPIRED = "auth:session-expired"
const CHANNEL_NAME = "crewship.auth"

/** ApiFetchInit deliberately omits `credentials` from the public type:
 *  the wrapper's whole point is that auth cookies always travel with
 *  the request, and a caller-supplied `credentials: "omit"` would
 *  silently disable the refresh-on-401 cycle and the path-scoped
 *  refresh cookie. The TypeScript Omit makes that misuse a compile
 *  error rather than a silent runtime bug. */
export interface ApiFetchInit extends Omit<RequestInit, "credentials"> {
  /** Skip the 401 → refresh path. Used internally by tryRefresh to
   *  avoid infinite recursion if the refresh endpoint itself 401s. */
  skipRefresh?: boolean
  /** For a request that belongs to one account: false once another account is
   *  signed in. A 401 that arrives after that says nothing about the new
   *  session, so it neither refreshes nor ends it. */
  sessionIsCurrent?: () => boolean
}

/** assertSameOrigin refuses cross-origin or non-/api/ URLs before the
 *  fetch leaves the page. The auth cookies the apiFetch wrapper attaches
 *  (`credentials: "include"`) would otherwise be sent to whatever host
 *  the caller passed — exactly the surface CodeQL js/client-side-request-
 *  forgery flags. The runtime guard means a caller that accidentally
 *  pipes a server URL through `apiFetch(externalRecord.callback_url)`
 *  fails loud at the call site instead of leaking the session cookie
 *  to the attacker-supplied origin.
 *
 *  Allowed inputs:
 *    - string starting with `/` (same-origin relative path)
 *    - URL whose origin matches window.location.origin
 *    - URL whose origin matches the configured server base (desktop shell /
 *      remote-server mode, lib/server-base.ts) — the ONE additional origin
 *      the credentials may travel to, chosen by the operator, not by data.
 *    - Request object whose URL matches the above
 *
 *  Server-side renders (window === undefined) skip the origin check
 *  because there's no cookie context to protect. */
function assertSameOrigin(input: RequestInfo | URL): string {
  const reject = (): never => {
    throw new Error("apiFetch: refusing cross-origin request — only same-origin /api/* URLs are allowed")
  }
  let urlStr: string
  if (typeof input === "string") {
    urlStr = input
  } else if (input instanceof URL) {
    urlStr = input.toString()
  } else {
    urlStr = input.url
  }
  if (typeof window === "undefined") return urlStr
  // Same-origin relative paths are the common case — accept without
  // parsing.
  if (urlStr.startsWith("/") && !urlStr.startsWith("//") && !urlStr.startsWith("/\\")) {
    return urlStr
  }
  let parsed: URL
  try {
    parsed = new URL(urlStr, window.location.origin)
  } catch {
    return reject()
  }
  if (parsed.origin !== window.location.origin && parsed.origin !== getServerOrigin()) {
    return reject()
  }
  return parsed.toString()
}

/** Centralised fetch with refresh-on-401-once + session-expired event. */

/**
 * Surfaces the two failure classes that are invisible from the UI: a 429 from
 * a request budget and any 5xx. Both present identically to a user — the
 * screen simply stops updating and the realtime stream reconnects — so a
 * report of "it broke" carries no evidence unless the console says which call
 * was rejected.
 *
 * Off unless `localStorage.crewshipDebug = "1"`, or always on in development.
 * Rate limiting is the one status worth shouting about even in production
 * builds, because it explains a whole session going quiet at once.
 */
function reportBadStatus(target: RequestInfo | URL, res: Response): void {
  if (res.ok) return
  const noisy = res.status === 429 || res.status >= 500
  if (!noisy) return
  let enabled = process.env.NODE_ENV !== "production"
  try {
    if (typeof localStorage !== "undefined" && localStorage.getItem("crewshipDebug") === "1") enabled = true
  } catch {
    // Private mode / disabled storage — fall back to the env default.
  }
  if (!enabled && res.status !== 429) return
  const url = typeof target === "string" ? target : String((target as Request).url ?? target)
  console.warn(
    res.status === 429
      ? `[crewship] 429 rate limited: ${url} — the request budget is exhausted; respect Retry-After before retrying.`
      : `[crewship] ${res.status} from ${url}`,
  )
}

export async function apiFetch(input: RequestInfo | URL, init?: ApiFetchInit): Promise<Response> {
  assertSameOrigin(input)
  // The session this request belongs to, taken before anything is awaited.
  const startedFor = requestSessionEpoch()
  const workspaceRequest = captureWorkspaceRequest(input, init)
  // Remote-server mode (desktop shell): prefix relative /api/* string paths
  // with the configured base. Same-origin default leaves input untouched.
  const target: RequestInfo | URL = typeof input === "string" ? withServerBase(input) : input
  const bearer = getAuthMode() === "bearer"
  // credentials goes AFTER the spread so callers can't override —
  // {credentials: "include", ...init} would let init.credentials win
  // and silently disable cookie auth. In bearer mode (desktop shell)
  // cookies are omitted — custom-scheme webview origins have no shared
  // cookie jar — and the shell-provisioned token rides Authorization.
  const initWithCreds: RequestInit = bearer
    ? { ...init, credentials: "omit", headers: bearerHeaders(init?.headers) }
    // Tagged here, so a repeat after a refresh still names the session it began in.
    : { ...withSessionTag(target, init), credentials: "include" }
  // Strip our internal-only flag before handing to fetch — `RequestInit`
  // would tolerate the extra field at runtime but it's cleaner not to
  // ship it across the wire.
  if (init?.skipRefresh !== undefined) {
    delete (initWithCreds as ApiFetchInit).skipRefresh
  }
  delete (initWithCreds as ApiFetchInit).sessionIsCurrent
  const ofAnotherSession = () => startedFor !== requestSessionEpoch() || init?.sessionIsCurrent?.() === false

  const res = await workspaceFetch(target, initWithCreds)
  observeUploadLimit(res)
  reportBadStatus(target, res)
  if (!ofAnotherSession()) noticeWorkspaceRefusal(res, workspaceRequest)
  // Bearer tokens are long-lived CLI-class credentials: there is no cookie
  // rotation to attempt, so a 401 is terminal for this request. Emit the
  // session-expired signal so the shell can re-pair.
  if (bearer) {
    if (res.status === 401 && !init?.skipRefresh) {
      const reason = await peekReason(res)
      if (!ofAnotherSession()) emitSessionExpired(reason ?? "session_expired")
    }
    return res
  }
  if (res.status !== 401 || init?.skipRefresh) return res

  // Reading reason is best-effort. Server emits {"error": "<reason>"}
  // alongside the WWW-Authenticate header. session_revoked / session_invalid
  // are terminal: refresh will not save us, redirect immediately.
  const reason = await peekReason(res)
  if (ofAnotherSession()) return res
  if (reason === "session_revoked" || reason === "session_invalid") {
    emitSessionExpired(reason)
    return res
  }

  // session_expired (or unknown): try refresh first. tryRefresh
  // distinguishes three outcomes — see RefreshResult — so we only
  // bounce to /login when the refresh endpoint itself returns 401
  // (the rightful "your session is gone" signal). A 5xx or network
  // failure means we can't tell yet; surface the original 401 to
  // the caller and let the page recover when the backend comes back,
  // rather than evicting valid sessions on every blip.
  const { result: refreshResult, reason: refreshReason } = await refreshShared()
  // Signed out or another account meanwhile: the outcome is about the session
  // before. It neither ends the new one nor sends this request under it.
  if (ofAnotherSession()) return res
  if (refreshResult === "session_changed") throw new SessionChangedError()
  if (refreshResult === "auth_failed") {
    // The refresh's own reason decides what happened to the session: a
    // dropped access cookie (no_credentials on the request) over a dead
    // refresh token is still an expired session, and no refresh cookie at
    // all (no_credentials from the refresh) is a visitor who never had one.
    emitSessionExpired(refreshReason ?? reason ?? "session_expired")
    return res
  }
  if (refreshResult === "retryable_failed") {
    // The original request hit a 401 with a refreshable reason, then
    // the refresh endpoint itself failed transiently (5xx, network
    // throw, abort). The user's session is presumably still valid;
    // we just couldn't rotate.
    //
    // Returning the original 401 here would lie to the caller —
    // hooks like use-auth and consumers that branch on 401/403 →
    // "logged out" would tear down auth-dependent flows even
    // though the cookies are still good. Synthesize a 503 instead
    // so the same loading-state / retry-button UI that any other
    // backend hiccup would trigger fires here too. The
    // X-Crewship-Refresh-Failed header is the machine-readable
    // signal; the JSON body is for humans tailing logs.
    return new Response(
      JSON.stringify({
        error: "refresh_unavailable",
        detail: "Token refresh endpoint unavailable; original request returned 401 but the session is likely still valid. Retry shortly.",
      }),
      {
        status: 503,
        statusText: "Service Unavailable",
        headers: {
          "Content-Type": "application/json",
          "X-Crewship-Refresh-Failed": "1",
          "Retry-After": "5",
        },
      },
    )
  }

  const replayable = bodyIsReplayable(initWithCreds.body) && inputIsReplayable(input)
  if (!replayable) {
    // Refresh worked, but we can't safely re-send this request.
    // Hand the original 401 back; the caller's next request will
    // use the new cookies and succeed.
    return res
  }

  // Refresh wrote new cookies; the retry inherits them via the same
  // `credentials: include` and lands on a fresh access token.
  assertWorkspaceRequest(workspaceRequest)
  const retried = await workspaceFetch(target, initWithCreds)
  observeUploadLimit(retried)
  if (!ofAnotherSession()) noticeWorkspaceRefusal(retried, workspaceRequest)
  return retried
}

/** bearerHeaders merges the shell token into caller headers without
 *  clobbering an explicit Authorization. */
function bearerHeaders(headers?: HeadersInit): Headers {
  const h = new Headers(headers)
  const token = getBearerToken()
  if (token && !h.has("Authorization")) {
    h.set("Authorization", `Bearer ${token}`)
  }
  return h
}

/** RefreshResult separates the three outcomes that need different
 *  handling. The previous boolean conflated "your refresh is dead"
 *  with "the backend is currently unreachable", which made every
 *  network blip look like a session expiry to the calling code.
 *
 *    ok                — refresh rotated; request can be retried.
 *    auth_failed       — server said 401: refresh token itself is
 *                        invalid/expired/revoked. Caller emits the
 *                        session-expired event.
 *    retryable_failed  — server unreachable, 5xx, or fetch threw.
 *                        Caller surfaces the original 401 without
 *                        bouncing the user to /login.
 *    session_changed   — the cookies hold another session than this
 *                        page's. Not an outage: nothing is asked again
 *                        until the page knows who is signed in.
 */
export type RefreshResult = "ok" | "auth_failed" | "retryable_failed" | "session_changed"

/** One refresh round-trip: its outcome and, for a 401, the server's reason. */
interface RefreshOutcome {
  result: RefreshResult
  reason: string | null
}

/** The refresh in flight and the session that started it. Requests of another
 *  session do not take over its outcome. */
let refreshInflight: { promise: Promise<RefreshOutcome>; session: number; tag: string | null } | null = null

/** tryRefresh dedupes concurrent refresh attempts. The first call wins
 *  the network round-trip; followers await its result without firing
 *  their own POST. After settle the promise is cleared so the next
 *  401 (e.g. 15 minutes later) starts fresh.
 *
 *  Cleanup happens synchronously inside the finally block. The earlier
 *  queueMicrotask version was racy under fake-timer test environments:
 *  the microtask could fire AFTER the next test had already started
 *  awaiting a fresh tryRefresh, leaving it observing a stale promise.
 *  Synchronous cleanup is fine — racers awaiting `refreshInflight`
 *  resolved their await before the finally block runs. */
/** REFRESH_TIMEOUT_MS bounds the shared refresh round-trip. Without it,
 *  every concurrent 401 awaits the same `refreshInflight` promise — if
 *  /api/auth/token/refresh hangs (proxy buffering, half-open TCP, …),
 *  the entire app stalls behind that single hung request. AbortController
 *  + setTimeout downgrades a stuck refresh into a retryable failure
 *  (which surfaces as the synthesized 503 in apiFetch), letting callers
 *  see a transport error instead of an indefinite spinner. */
const REFRESH_TIMEOUT_MS = 10_000

/** A refresh rotates the refresh token, and its response carries the only
 *  copy of the new one: the server answers a second use of the old token as
 *  a replay and revokes the session (nextauth.go RefreshToken). The cookie
 *  jar is shared by every tab of the origin, but `refreshInflight` above
 *  single-flights only within one document.
 *
 *  - Tabs: the round trip runs under an exclusive Web Lock, held until the
 *    response (and so its Set-Cookie) has arrived. A refresh in another tab
 *    waits and then presents the rotated token. Without the Locks API it runs
 *    unlocked, exactly as before.
 *  - A document replaced mid-refresh: the request is `keepalive`, so the
 *    browser completes it and stores its cookies after the page is gone. The
 *    lock is released at unload, so a new document that refreshes before that
 *    response lands can still collide; the known trigger (the library opening
 *    a just-created artifact by slug, mounting the editor, then reloading as
 *    /artifacts/<id>) is removed in the library.
 *  - One refresh for all tabs: a tab that finishes a refresh says so on the
 *    `crewship.auth.refresh` BroadcastChannel before it releases the lock. A
 *    tab that was waiting for the lock and heard it does not rotate again —
 *    the shared jar already holds the new tokens. Without the Locks API a tab
 *    that hears another tab start a refresh waits for that tab's result
 *    (bounded by REFRESH_TIMEOUT_MS) instead of sending the same token.
 *  - What still races (no Locks and the start message not yet delivered, or a
 *    replaced page) is covered by the server: the token the last rotation
 *    consumed, presented again within a few seconds by the same client, is
 *    answered with the current token instead of revoking the session
 *    (sessions.RefreshReuseGrace). */
export const REFRESH_LOCK = "crewship-auth-refresh"
/** Bound on waiting for another tab's refresh; its own request aborts at REFRESH_TIMEOUT_MS. */
const REFRESH_LOCK_WAIT_MS = 2 * REFRESH_TIMEOUT_MS

interface LockManagerLike {
  request<T>(name: string, options: { mode: "exclusive"; signal?: AbortSignal }, run: () => Promise<T>): Promise<T>
}

function refreshLocks(): LockManagerLike | null {
  if (typeof navigator === "undefined") return null
  const locks = (navigator as Navigator & { locks?: LockManagerLike }).locks
  return locks && typeof locks.request === "function" ? locks : null
}

/** Channel tabs use to share one refresh. Separate from CHANNEL_NAME so its
 *  chatter never reaches the AuthProvider's session-end listener. */
export const REFRESH_CHANNEL = "crewship.auth.refresh"

type RefreshPeerMessage =
  | { type: "refresh-start"; from: string }
  | { type: "refresh-done"; from: string; result: RefreshResult }

/** Identifies this document's messages, so a tab never answers itself. */
const DOCUMENT_ID = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`

/** Successful refreshes other tabs have reported. A refresh compares it with
 *  the value it saw when it started: only a refresh that finished WHILE this
 *  one waited proves the shared jar already holds fresh tokens. */
let peerOkCount = 0
/** Other tabs' refreshes in flight (sender → give-up time), for the no-Locks fallback. */
const peersInflight = new Map<string, number>()
const peerDoneWaiters = new Set<() => void>()
let refreshChannel: BroadcastChannel | null | undefined

function getRefreshChannel(): BroadcastChannel | null {
  if (refreshChannel !== undefined) return refreshChannel
  refreshChannel = null
  if (typeof window === "undefined" || typeof BroadcastChannel === "undefined") return null
  try {
    const channel = new BroadcastChannel(REFRESH_CHANNEL)
    channel.onmessage = (ev: MessageEvent) => onPeerRefreshMessage(ev.data)
    // Node (tests, SSR tooling) keeps the process alive for an open channel.
    const nodeChannel: BroadcastChannel & { unref?: () => void } = channel
    nodeChannel.unref?.()
    refreshChannel = channel
  } catch {
    refreshChannel = null
  }
  return refreshChannel
}

function onPeerRefreshMessage(data: unknown): void {
  const msg = data as Partial<RefreshPeerMessage> | null
  if (!msg || typeof msg.from !== "string" || msg.from === DOCUMENT_ID) return
  if (msg.type === "refresh-start") {
    peersInflight.set(msg.from, Date.now() + REFRESH_TIMEOUT_MS)
    return
  }
  if (msg.type === "refresh-done") {
    peersInflight.delete(msg.from)
    if (msg.result === "ok") peerOkCount++
    for (const wake of [...peerDoneWaiters]) wake()
  }
}

function postRefreshPeer(channel: BroadcastChannel | null, msg: RefreshPeerMessage): void {
  try {
    channel?.postMessage(msg)
  } catch {
    // A closed or throttled channel only costs the other tabs a redundant
    // rotation, which the server tolerates.
  }
}

/** Latest give-up time of another tab's refresh in flight, 0 when none. */
function peerRefreshDeadline(): number {
  const now = Date.now()
  let until = 0
  for (const [from, deadline] of peersInflight) {
    if (deadline <= now) peersInflight.delete(from)
    else until = Math.max(until, deadline)
  }
  return until
}

/** Without Web Locks, take one deadline from the peers already in flight.
 *  Later starts cannot extend it. Any success is enough for our shared jar. */
function waitForPeerRefreshes(until: number, peerOkAtStart: number): Promise<void> {
  return new Promise<void>((resolve) => {
    const done = () => {
      clearTimeout(timer)
      peerDoneWaiters.delete(onPeerDone)
      resolve()
    }
    const onPeerDone = () => {
      if (peerOkCount > peerOkAtStart || peerRefreshDeadline() === 0) done()
    }
    const timer = setTimeout(done, Math.min(REFRESH_TIMEOUT_MS, Math.max(0, until - Date.now())))
    peerDoneWaiters.add(onPeerDone)
  })
}

export async function tryRefresh(): Promise<RefreshResult> {
  return (await refreshShared()).result
}

/** For asking who is signed in: renews whichever session the cookies hold, not only this page's. */
export async function refreshAnySession(): Promise<RefreshResult> {
  return (await refreshShared(null)).result
}

function refreshShared(tag: string | null = requestSessionTag()): Promise<RefreshOutcome> {
  const session = requestSessionEpoch()
  if (refreshInflight?.session === session && refreshInflight.tag === tag) return refreshInflight.promise
  const channel = getRefreshChannel()
  const peerOkAtStart = peerOkCount
  const sharedRoundTrip = async (): Promise<RefreshOutcome> => {
    // The wait can outlast the session it was for. Then nothing is sent, and another tab's success is not its own.
    if (requestSessionEpoch() !== session) return { result: "retryable_failed", reason: null }
    // Another tab rotated while this one waited: its Set-Cookie is already in
    // the shared jar, so a second rotation would only spend the token.
    if (peerOkCount > peerOkAtStart) return { result: "ok", reason: null }
    postRefreshPeer(channel, { type: "refresh-start", from: DOCUMENT_ID })
    let outcome: RefreshOutcome = { result: "retryable_failed", reason: null }
    try {
      outcome = await roundTrip()
      return outcome
    } finally {
      // Before the lock is released, so a waiting tab hears it first.
      postRefreshPeer(channel, { type: "refresh-done", from: DOCUMENT_ID, result: outcome.result })
    }
  }
  const roundTrip = async (): Promise<RefreshOutcome> => {
    const controller = new AbortController()
    const timer = setTimeout(() => controller.abort(), REFRESH_TIMEOUT_MS)
    try {
      // withServerBase: remote-server cookie mode refreshes against the
      // configured server; same-origin default is byte-identical. (Bearer
      // mode never reaches tryRefresh — apiFetch returns early.)
      const r = await fetch(withServerBase(REFRESH_PATH), {
        method: "POST",
        credentials: "include",
        headers: { Accept: "application/json", ...(tag === null ? {} : { [SESSION_TAG_HEADER]: tag }) },
        signal: controller.signal,
        keepalive: true,
      })
      if (r.ok) return { result: "ok", reason: null }
      if (isSessionChanged(r)) {
        reportSessionChanged(tag)
        return { result: "session_changed", reason: null }
      }
      // Only a 401 from the refresh endpoint is "your session is gone".
      // 5xx / 502 / 503 / 504 / 429 / anything else means the server
      // is temporarily unhappy; the user's cookies are still valid in
      // principle, just not actionable until the backend recovers.
      if (r.status === 401) return { result: "auth_failed", reason: await peekReason(r) }
      return { result: "retryable_failed", reason: null }
    } catch {
      // Network rejection / abort (timeout) / DNS / etc. — transient.
      // Includes the abort our own setTimeout fires when the backend
      // hangs past REFRESH_TIMEOUT_MS.
      return { result: "retryable_failed", reason: null }
    } finally {
      clearTimeout(timer)
    }
  }
  const locks = refreshLocks()
  const peerDeadline = locks ? 0 : peerRefreshDeadline()
  const outcome: Promise<RefreshOutcome> = locks
    ? (async () => {
        // The wait for another tab is bounded separately; the round trip's
        // own timeout starts once this tab holds the lock.
        const wait = new AbortController()
        const timer = setTimeout(() => wait.abort(), REFRESH_LOCK_WAIT_MS)
        try {
          return await locks.request(REFRESH_LOCK, { mode: "exclusive", signal: wait.signal }, () => {
            clearTimeout(timer)
            return sharedRoundTrip()
          })
        } catch {
          // The lock was not granted in time: nothing was sent, so the
          // cookies are untouched. Transient, like a refresh that timed out.
          return { result: "retryable_failed", reason: null }
        } finally {
          clearTimeout(timer)
        }
      })()
    : peerDeadline === 0
      ? // Nobody else is refreshing: send now, synchronously, as before.
        sharedRoundTrip()
      : (async () => {
          await waitForPeerRefreshes(peerDeadline, peerOkAtStart)
          return sharedRoundTrip()
        })()
  // The answer can come after the session it was for. To whoever waits it is then no renewal of theirs.
  const promise = outcome.then((settled): RefreshOutcome => requestSessionEpoch() === session ? settled : { result: "retryable_failed", reason: null })
  refreshInflight = { promise, session, tag }
  promise.finally(() => {
    if (refreshInflight?.promise === promise) refreshInflight = null
  })
  return promise
}

/** _resetRefreshInflightForTesting is exported only for vitest; production
 *  code must never call it. Clears the in-flight cache between test
 *  cases so a previous test's resolution doesn't pollute the next. */
export function _resetRefreshInflightForTesting(): void {
  refreshInflight = null
  peerOkCount = 0
  peersInflight.clear()
  peerDoneWaiters.clear()
}

let authChannel: BroadcastChannel | null = null
function getAuthChannel(): BroadcastChannel | null {
  if (typeof window === "undefined" || typeof BroadcastChannel === "undefined") {
    return null
  }
  if (!authChannel) {
    try {
      authChannel = new BroadcastChannel(CHANNEL_NAME)
    } catch {
      authChannel = null
    }
  }
  return authChannel
}

/** emitSessionExpired fires the local custom event AND posts to the
 *  cross-tab BroadcastChannel. Idempotent across rapid-fire callers
 *  via the in-flight guard inside the AuthProvider listener — this
 *  function itself is fire-and-forget. */
function emitSessionExpired(reason: string): void {
  if (typeof window === "undefined") return
  window.dispatchEvent(new CustomEvent(EVENT_SESSION_EXPIRED, { detail: { reason } }))
  getAuthChannel()?.postMessage({ type: "session-expired", reason })
}

/** broadcastSignOut is what AuthProvider.signOut() calls so other tabs
 *  also drop their UI state. Different event from session-expired — a
 *  user-initiated logout shouldn't show the "your session expired"
 *  toast in the other tab, just a clean redirect. */
export function broadcastSignOut(human?: string): void {
  getAuthChannel()?.postMessage(human ? { type: "signout", human } : { type: "signout" })
}

/** broadcastSessionExpired is the public mirror of emitSessionExpired —
 *  exported so other auth-failure detectors (use-websocket close 4401,
 *  in-stream session_revoked frames) reach the same propagation path
 *  as HTTP-detected expiry: local CustomEvent + cross-tab BroadcastChannel.
 *
 *  Without this, a WS-only failure would only redirect the tab whose
 *  socket died; sibling tabs would keep showing stale UI until they
 *  themselves tried an HTTP request. */
export function broadcastSessionExpired(reason: string): void {
  emitSessionExpired(reason)
}

export const AUTH_EVENT = EVENT_SESSION_EXPIRED
export const AUTH_CHANNEL = CHANNEL_NAME

/** peekReason reads the JSON error body without consuming the original
 *  Response (we may need to return it). It clones first so the caller
 *  can still call .json()/.text() on the original. */
async function peekReason(res: Response): Promise<string | null> {
  try {
    const clone = res.clone()
    const data = await clone.json()
    if (typeof data?.error === "string") return data.error
    return null
  } catch {
    return null
  }
}
