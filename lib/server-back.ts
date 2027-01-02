/**
 * Notices, from the requests this tab makes anyway, that the server answers again after it did not. The browser's own
 * `online` event says nothing when only the way to the server was gone and the computer's network stayed up. Nothing here
 * sends a request, and hearing it grants no access: whoever waits only asks its own question sooner.
 */

/** Statuses a proxy or a starting server gives in place of an answer. */
const NO_SERVER = new Set([502, 503, 504])
/** A request given up after this long without an answer also says that the server did not answer. */
const STALLED_MS = 10_000
/** Everyone who waits asks at a random moment within this, so a server that is back is not asked by all at once. */
export const SERVER_BACK_SPREAD_MS = 2_000
/** After an ask that did not help, the next one waits this long; twice as long each time up to `maxGapMs`. */
export const SERVER_BACK_GAP_MS = 5_000

/** On every answer of Crewship's own API (VersionHeader in internal/api/middleware.go), on none that a proxy makes up. */
const OWN_HEADER = "X-Crewship-Server-Version"

/** Whether the server itself says that this answer is its own. A server without a version does not, nor one on another
 * origin: that alone proves nothing. */
export function namesItself(response: Response): boolean {
  try { return response.headers.get(OWN_HEADER) !== null } catch { return false }
}
/** A proxy's own word that it did not reach the server. It says nothing about what was asked, like no answer at all.
 * Only for a caller to whom the same server has named itself before: otherwise this may be the server's own 503. */
export function serverNotReached(response: Response): boolean {
  return NO_SERVER.has(response.status) && !namesItself(response)
}

let failedAt: number | undefined
/** When the server last answered, and the newest `Date` it gave: an answer from the browser's cache is no newer. */
let answeredAt = -Infinity, newestDate = -Infinity
/** Whether this page can see the header at all: a build without a version does not send it, another origin hides it. */
let ownHeaderSeen = false
/** Told how long the server had not answered. */
const listeners = new Set<(silentMs: number) => void>()

function announce(): void {
  const silentMs = performance.now() - answeredAt
  failedAt = undefined
  answeredAt = performance.now()
  for (const listener of [...listeners]) {
    try { listener(silentMs) } catch { /* One listener cannot keep the news from the others. */ }
  }
}

/** Whether the server itself answered just now, and not a proxy in front of it or the browser's cache. */
function answeredNow(response: Response): boolean {
  if (response.headers.get(OWN_HEADER) !== null) ownHeaderSeen = true
  else if (ownHeaderSeen) return false
  const date = Date.parse(response.headers.get("Date") ?? "")
  if (Number.isNaN(date)) return true
  if (date <= newestDate) return false
  newestDate = date
  return true
}

/**
 * The same, but a failure to read the headers never becomes a failure of the request. Such an answer counts only
 * until the server's own header was first seen; after that, nothing shows that the server itself sent it.
 */
function countsAsAnswer(response: Response): boolean {
  try { return answeredNow(response) } catch { return !ownHeaderSeen }
}

/** Runs one request to the server and notes whether it was answered. The result is passed on unchanged. */
export async function observeServer(send: () => Promise<Response>, signal?: AbortSignal | null): Promise<Response> {
  const sent = performance.now()
  let response: Response
  try {
    response = await send()
  } catch (error) {
    if (!signal?.aborted || performance.now() - sent >= STALLED_MS) failedAt = performance.now()
    throw error
  }
  if (NO_SERVER.has(response?.status)) failedAt = performance.now()
  else if (countsAsAnswer(response)) {
    // An answer to a request older than the failure may come from before it.
    if (failedAt !== undefined && sent >= failedAt) announce()
    else answeredAt = performance.now()
  }
  return response
}

/** A dropped live connection is open again. */
export function serverReconnected(): void { announce() }

/**
 * Calls `ask` soon after the server is back, while `waiting` says there is something to ask: once per return, at a
 * random moment, and never in a hidden tab, which asks when it is shown. `maxGapMs` is for an ask that costs the
 * server more than one question: while only a part of the server answers, it comes ever more rarely. After a longer
 * silence of the whole server its return counts as a new one, whatever an earlier ask came to.
 */
export function watchServerBack({ waiting, ask, maxGapMs = SERVER_BACK_GAP_MS }: { waiting(): boolean; ask(): void; maxGapMs?: number }): () => void {
  let timer: ReturnType<typeof setTimeout> | undefined, missed = false, fresh = false, askedAt = -Infinity, gap = 0
  const hidden = () => document.visibilityState === "hidden"
  const heard = (silentMs: number) => {
    const again = silentMs >= maxGapMs / 2
    if (again || !waiting()) gap = 0
    if (!waiting()) { missed = false; return }
    if (hidden()) { missed = true; return }
    // One wait at a time; the one left from an earlier return gives way to a new return.
    if (timer !== undefined && (!again || fresh)) return
    clearTimeout(timer)
    fresh = gap === 0
    timer = setTimeout(() => {
      timer = undefined
      if (!waiting()) return
      if (hidden()) { missed = true; return }
      askedAt = performance.now()
      gap = Math.min(maxGapMs, gap ? gap * 2 : SERVER_BACK_GAP_MS)
      ask()
    }, Math.max(0, askedAt + gap - performance.now()) + Math.random() * SERVER_BACK_SPREAD_MS)
  }
  const shown = () => { if (missed && !hidden()) { missed = false; heard(0) } }
  listeners.add(heard)
  document.addEventListener("visibilitychange", shown)
  return () => {
    listeners.delete(heard)
    clearTimeout(timer)
    document.removeEventListener("visibilitychange", shown)
  }
}
