"use client"

import {
  createContext,
  useContext,
  useState,
  useEffect,
  useLayoutEffect,
  useCallback,
  useRef,
  type ReactNode,
} from "react"
import { forgetRoutineAttempts } from "@/lib/routine-attempts"
import { forgetQueuedEdits } from "@/lib/queued-edit-sign-out"
import { z } from "zod"
import { QueryClientContext } from "@tanstack/react-query"
import { AUTH_EVENT, AUTH_CHANNEL, broadcastSignOut, refreshAnySession } from "@/lib/api-fetch"
import { onRequestSessionChanged, SessionChangedError, setRequestSessionTag, settleSessionQuestion } from "@/lib/workspace-availability"
import { getAuthMode, serverFetch } from "@/lib/server-base"
import { beginSignIn, keepSignIn, settleSignIn, signInField, siteDataBlocked, withdrawSignIn, SIGN_IN_CHANGED, SIGN_IN_NOT_KEPT, SITE_DATA_BLOCKED, type SignInAttempt } from "@/lib/browser-sign-in"
import { setPublicOrigin } from "@/lib/public-address"
import { purgeOtherE2Recovery } from "@/lib/chat-e2-recovery"
import { sweepAskDrafts } from "@/components/features/chat/ask-draft"
import { clearStaleCache } from "@/lib/stale-cache"
import { isKnownAppPath } from "@/lib/app-routes"
import { SIGNED_OUT_URL, rememberSignedOut, signedOutKind } from "@/lib/signed-out"
import { suspendOtherDocumentDrafts, captureDocumentDrafts, removeCapturedDocumentDrafts } from "@/lib/document-queue"
import { clearSignOut, recordSignOut, sweepSignOuts } from "@/lib/document-draft-sign-out"
import { suspendOtherArtifactDrafts, finishArtifactDraftIdentity, captureArtifactDrafts, removeCapturedArtifactDrafts, captureLegacyLocalDrafts, removeCapturedLegacyLocalDrafts } from "@/lib/artifact-drafts"

import { storageDidNotAnswer } from "@/lib/draft-storage-wait"
import { beginLocalDraftIdentity, finishLocalDraftIdentity, PendingSheetDraftCapture } from "@/lib/local-draft-seal"
import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"

const SIGN_IN_ERRORS: Record<string, string> = {
  CredentialsSignin: "Invalid email or password",
  AccountSuspended: "This account is suspended. Contact the person who administers this Crewship server.",
}

/** On the root element while a page that came back from the browser's history is hidden (app/globals.css). */
const RETURN_CHECK = "data-return-check"

const DRAFT_DISCARD_WARNING = "Signing out can permanently delete local recovery copies of your unsaved artifact and document work. Download or copy any draft you need first. Continue? New changes arriving during sign-out are kept."
/** Sign-out's draft warning goes through the shell's ConfirmHost; a root without one (a unit test) falls back to the browser prompt. */
function confirmDraftDiscard(): Promise<boolean> {
  if (!confirmHostMounted()) return Promise.resolve(window.confirm(DRAFT_DISCARD_WARNING))
  return askConfirm({
    title: "Sign out and delete local recovery copies?",
    description: "Signing out can permanently delete local recovery copies of your unsaved artifact and document work. Download or copy any draft you need first. New changes arriving during sign-out are kept.",
    confirmLabel: "Sign out",
    cancelLabel: "Keep my drafts",
    destructive: true,
  })
}

const SIGN_OUT_UNFINISHED = "Crewship could not confirm the sign-out, so you may still be signed in on this device."
function askSignOutAgain(): Promise<boolean> {
  if (!confirmHostMounted()) return Promise.resolve(window.confirm(`${SIGN_OUT_UNFINISHED} Try again?`))
  return askConfirm({ title: "Sign-out did not finish", description: SIGN_OUT_UNFINISHED, confirmLabel: "Try again", cancelLabel: "Not now" })
}

async function preserveDraftsForIdentity(human: string | null, answerMs?: number) {
  const generation = beginLocalDraftIdentity(human)
  const patience: [number?] = answerMs === undefined ? [] : [answerMs]
  await Promise.all([suspendOtherDocumentDrafts(human, ...patience), suspendOtherArtifactDrafts(human, ...patience)])
  finishArtifactDraftIdentity(human)
  finishLocalDraftIdentity(human, generation)
  return generation
}

/** Give a still-open Sheet a chance to finish writing its last local draft. */
export const sessionEndDraftRetry = { delaysMs: [500, 1500, 3000] }

/**
 * Before anybody is admitted, the step above erases what other people left unsealed in this browser.
 * A busy computer answers later than the storage's own two seconds although nothing is wrong, so a
 * page that holds nobody's work yet asks again with these longer deadlines, half a minute in all.
 * Nobody is admitted meanwhile. A storage that refuses is reported at once.
 */
export const startDraftPatience = { answerMs: [2_000, 4_000, 8_000, 16_000] }

async function admitWhenStorageAnswers(human: string | null, wanted: () => boolean): Promise<{ generation: number; waited: boolean }> {
  for (let attempt = 0; ; attempt++) {
    try { return { generation: await preserveDraftsForIdentity(human, startDraftPatience.answerMs[attempt]), waited: attempt > 0 } }
    catch (error) { if (!storageDidNotAnswer(error) || attempt >= startDraftPatience.answerMs.length - 1 || !wanted()) throw error }
  }
}

async function preserveDraftsPatiently(human: string | null, wanted: () => boolean) {
  for (let attempt = 0; ; attempt++) {
    try { return await preserveDraftsForIdentity(human) }
    catch (error) {
      if (!(error instanceof PendingSheetDraftCapture)) throw error
      const wait = sessionEndDraftRetry.delaysMs[attempt]
      if (wait === undefined) throw error
      await new Promise(resolve => setTimeout(resolve, wait))
      // Trying again would put away the work of whoever was admitted meanwhile.
      if (!wanted()) throw error
    }
  }
}

const sessionSchema = z.object({
  user: z.object({
    id: z.string(),
    name: z.string().optional().default(""),
    email: z.string().optional().default(""),
    // Served by /api/auth/session from the live users row, so an upload is
    // visible on the next refresh() instead of waiting for a token rotation.
    // "" means the user has none — the caller falls back to initials.
    avatar_url: z.string().optional().default(""),
    // Administers the instance (the Admin console is theirs). A workspace
    // role does not decide this; the server does, per request.
    is_instance_admin: z.boolean().optional().default(false),
  }),
  expires: z.string(),
  // Where people outside open this server; "" when the operator set none.
  public_url: z.string().optional().default(""),
  // Names this very sign-in; "" from a server that does not send one.
  session_tag: z.string().optional().default(""),
})

const csrfSchema = z.object({
  csrfToken: z.string(),
})

type AuthSession = z.infer<typeof sessionSchema>

type AuthStatus = "loading" | "authenticated" | "unauthenticated"

interface AuthContextValue {
  session: AuthSession | null
  status: AuthStatus
  /** `status` and `retryAfter` (seconds) are set when the server refused with
   *  a status the page words on its own, e.g. 429 from the sign-in limiter. */
  /** `changed`: another sign-in of this browser came first. Nothing was signed in. */
  signIn: (email: string, password: string) => Promise<{ ok: boolean; error?: string; status?: number; retryAfter?: number; changed?: boolean }>
  /** Resolves false when the server did not confirm the sign-out (the
   *  session is still alive), so the caller does not say "signed out". */
  signOut: () => Promise<boolean | void>
  /** The person logged out here and the server confirmed it: not a session that
   *  ran out, and not a visitor who never had one. */
  signedOut?: boolean
  refresh: () => Promise<void>
  /** Takes over a sign-in the server accepted; false when the browser did not keep it and it was ended. */
  acceptSignIn: (attempt: SignInAttempt) => Promise<boolean>
  /**
   * Set while a cold load cannot reach the backend at all (#3787): the status
   * stays "loading" — nobody is signed out — and the app shows "Crewship is
   * restarting" with the time of the next try. Optional so test doubles need
   * not supply it.
   */
  unreachable?: { retryAt: number } | null
  /** Try the session again now instead of at `unreachable.retryAt`. */
  retryNow?: () => void
}

const AuthContext = createContext<AuthContextValue | null>(null)

/**
 * Session-poll retry policy. A 429 (rate limited), a 5xx/408 (transient
 * backend hiccup), or a network blip on /api/auth/session is NOT a
 * "you're logged out" signal — the user's cookies may be perfectly valid.
 * refresh() retries these instead of dropping the session, so hammering
 * refresh or a momentary outage can never evict a logged-in user.
 *
 * These are module-level (not const) solely so tests can collapse the backoff
 * to near-zero; production never reassigns them.
 */
export const sessionRetryPolicy = {
  maxAttempts: 5,
  baseMs: 500,
  capMs: 8000,
  /** After the attempts above, a cold load that never reached the backend
   *  tries once every this many ms ("Next try in N s"). */
  unreachableRetryMs: 10_000,
}

type SessionResult =
  // Definitive answer from the backend: a valid session, or `null` meaning
  // genuinely not authenticated (empty {} body, 401/403, revoked cookie).
  | { kind: "settled"; session: AuthSession | null }
  // Transient failure (429 / 5xx / 408 / network) — retry, never log out.
  | { kind: "retry"; retryAfterMs?: number }

function parseRetryAfterMs(res: Response): number | undefined {
  try {
    const raw = res.headers?.get?.("Retry-After")
    if (!raw) return undefined
    const secs = Number(raw)
    if (!Number.isFinite(secs) || secs < 0) return undefined
    return Math.min(secs * 1000, sessionRetryPolicy.capMs)
  } catch {
    return undefined
  }
}

/**
 * The session endpoint reads only the access cookie, which lives 15 minutes.
 * Opening the app later than that says "nobody" although the refresh cookie
 * still holds the session, so "nobody" counts only once a refresh was refused.
 * The login page keeps its form without asking.
 * Once `wanted` is over nothing more is sent: a refresh would renew whichever session replaced this one.
 */
async function fetchSession(wanted: () => boolean): Promise<SessionResult> {
  const first = await readSession()
  if (!wanted()) return { kind: "retry" }
  if (first.kind !== "settled" || first.session || getAuthMode() === "bearer" || window.location.pathname === "/login") return first
  const refreshed = await refreshAnySession()
  if (refreshed === "auth_failed") return first
  if (!wanted()) return { kind: "retry" }
  return refreshed === "ok" ? readSession() : { kind: "retry" }
}

async function readSession(): Promise<SessionResult> {
  try {

    const res = await serverFetch("/api/auth/session")
    // Transient, retryable statuses must not read as a logout. 429: the
    // rate limiter fired (a burst of refreshes). 408/5xx: the backend hit
    // a transient error and deliberately left the auth cookies intact
    // (see NextAuthHandler.Session) so the next probe can recover.
    if (res.status === 429 || res.status === 408 || res.status >= 500) {
      return { kind: "retry", retryAfterMs: parseRetryAfterMs(res) }
    }
    if (!res.ok) {
      // 401/403/other 4xx — a definitive "not authenticated".
      return { kind: "settled", session: null }
    }
    const data = await res.json()
    const parsed = sessionSchema.safeParse(data)
    return { kind: "settled", session: parsed.success ? parsed.data : null }
  } catch {
    // Network error / unreadable body — treat as transient, not a logout.
    return { kind: "retry" }
  }
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

/** Asks who is signed in, backing off while the server cannot answer. Null once the attempts are used
 *  up or `wanted` is over: then nobody knows. */
async function askWhoIsSignedIn(wanted: () => boolean): Promise<{ session: AuthSession | null } | null> {
  for (let attempt = 0; wanted(); attempt++) {
    const result = await fetchSession(wanted)
    if (!wanted()) return null
    if (result.kind === "settled") return result
    // Transient failure: never downgrade the session here. Back off and
    // retry up to the policy limit.
    if (attempt >= sessionRetryPolicy.maxAttempts - 1) return null
    await sleep(Math.min(
      result.retryAfterMs ?? sessionRetryPolicy.baseMs * 2 ** attempt,
      sessionRetryPolicy.capMs,
    ))
  }
  return null
}

async function fetchCsrfToken(): Promise<string | null> {
  try {
     
    const res = await serverFetch("/api/auth/csrf")
    if (!res.ok) return null
    const data = await res.json()
    const parsed = csrfSchema.safeParse(data)
    return parsed.success ? parsed.data.csrfToken : null
  } catch {
    return null
  }
}

interface AuthProviderProps {
  children: ReactNode
}

/** Provides auth context (session, signIn, signOut) to the component tree. */
export function AuthProvider({ children }: AuthProviderProps) {
  const [session, setSession] = useState<AuthSession | null>(null)
  const [status, setStatus] = useState<AuthStatus>("loading")
  // Kept here: a sign-out mounts everything below anew, layouts included.
  const [signedOut, setSignedOut] = useState(false)
  const [draftAdmission, setDraftAdmission] = useState(0)
  // Last admitted identity transition. Only a tree a person used can hold their
  // drafts or editors, so only a change after one remounts it.
  const admitted = useRef<{ generation: number; human: string | null } | null>(null)
  // Absent only where the provider is mounted without the app's shell.
  const queries = useContext(QueryClientContext)
  const cachesOf = useRef<string | null>(null)
  const [draftRecovery, setDraftRecovery] = useState<{ retry: () => Promise<void> } | null>(null)
  const [draftRetrying, setDraftRetrying] = useState(false)
  const retryDraftTransition = useRef<() => Promise<void>>(async () => {})
  const [unreachable, setUnreachable] = useState<{ retryAt: number } | null>(null)
  // The browser brought this page back from its history as it was. It stays hidden until the server names the person.
  const [returned, setReturned] = useState<"asking" | "unreachable" | "signed-out" | null>(null)
  const askAfterReturn = useRef<() => void>(() => {})
  // The server refused this page's session and no newer answer has been accepted: nothing may uncover the page.
  const refusedRef = useRef(false)
  const recoveringRef = useRef(false)
  useLayoutEffect(() => { recoveringRef.current = draftRecovery !== null }, [draftRecovery])
  // After the commit: the page of somebody else is gone from the document before anything is shown.
  useLayoutEffect(() => { if (!returned && !refusedRef.current) { document.documentElement.removeAttribute(RETURN_CHECK); settleSessionQuestion() } }, [returned])
  // Mirrors for the redirect listener and the retry loop, which are created
  // once and would otherwise read the values of the render that made them.
  const sessionRef = useRef<AuthSession | null>(null)
  const statusRef = useRef<AuthStatus>("loading")
  const unreachableTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  useEffect(() => { sessionRef.current = session }, [session])
  // Runs without a server: a tab that died mid sign-out is answered here.
  useEffect(() => { void sweepSignOuts().catch(() => {}); sweepAskDrafts() }, [])
  useEffect(() => { statusRef.current = status }, [status])

  // Monotonic generation guard: a newer refresh() (e.g. one fired by signIn)
  // supersedes any retry loop still backing off, so a stale loop can't
  // clobber fresh session state.
  const refreshGen = useRef(0)
  const signingOut = useRef(false)

  // Set once a start had to wait for the storage: the session read before that wait proves nothing,
  // so nobody is admitted until the server names them again after the cleanup made for them.
  const confirmPerson = useRef(false)
  const probeRef = useRef<(gen: number) => Promise<void>>(async () => {})
  const tryServerLater = useCallback((gen: number) => {
    const ms = sessionRetryPolicy.unreachableRetryMs
    setUnreachable({ retryAt: Date.now() + ms })
    unreachableTimer.current = setTimeout(() => { void probeRef.current(gen) }, ms)
  }, [])

  const settle = useCallback(async (next: AuthSession | null, gen: number) => {
    if (gen !== refreshGen.current) return
    clearTimeout(unreachableTimer.current)
    unreachableTimer.current = undefined
    let admission: number
    for (let changes = 0; ; changes++) {
      const human = next?.user.id ?? null
      purgeOtherE2Recovery(human)
      try {
        if (admitted.current?.human) admission = await preserveDraftsForIdentity(human)
        else {
          const start = await admitWhenStorageAnswers(human, () => gen === refreshGen.current)
          if (gen !== refreshGen.current) return
          admission = start.generation
          if (start.waited) confirmPerson.current = true
        }
      }
      catch { if (gen === refreshGen.current) setDraftRecovery({ retry: () => retryDraftTransition.current() }); return }
      if (gen !== refreshGen.current) return
      await sweepSignOuts().catch(() => {})
      if (gen !== refreshGen.current) return
      if (admitted.current?.human || !confirmPerson.current) break
      const latest = await askWhoIsSignedIn(() => gen === refreshGen.current)
      if (gen !== refreshGen.current) return
      if (!latest) { tryServerLater(gen); return }
      next = latest.session
      if ((next?.user.id ?? null) === human) break
      // Cleanup covered a different person. If the session keeps switching,
      // wait for an explicit retry instead of looping or admitting either one.
      if (changes >= 3) {
        setDraftRecovery({ retry: () => retryDraftTransition.current() })
        return
      }
    }
    confirmPerson.current = false
    // The cold load and signed-out pages hold nothing of a person, so admitting
    // one there keeps the tree (and anything typed meanwhile) mounted.
    if (admitted.current?.human && admitted.current.generation !== admission) setDraftAdmission(admission)
    // What is kept in memory belongs to the person it was read for.
    const person = next?.user.id ?? null
    if (cachesOf.current && cachesOf.current !== person) {
      clearStaleCache()
      queries?.clear()
    }
    cachesOf.current = person
    admitted.current = { generation: admission, human: next?.user.id ?? null }
    setDraftRecovery(null)
    setUnreachable(null)
    refusedRef.current = false
    setReturned(null)
    setRequestSessionTag(next?.user.id ?? null, next?.session_tag || null)
    sessionRef.current = next
    statusRef.current = next ? "authenticated" : "unauthenticated"
    // Only with the accepted session: an older answer that comes late changes nothing.
    setPublicOrigin(next?.public_url)
    setSession(next)
    if (next) setSignedOut(false)
    setStatus(next ? "authenticated" : "unauthenticated")
  }, [tryServerLater, queries])

  // A cold load that has never reached the backend: one attempt per
  // unreachableRetryMs until it answers. The status stays "loading" the whole
  // time — a server that is restarting has not signed anybody out.
  const probe = useCallback(async (gen: number) => {
    clearTimeout(unreachableTimer.current)
    unreachableTimer.current = undefined
    if (gen !== refreshGen.current) return
    const result = await fetchSession(() => gen === refreshGen.current)
    if (gen !== refreshGen.current) return
    if (result.kind === "settled") {
      await settle(result.session, gen)
      return
    }
    tryServerLater(gen)
  }, [settle, tryServerLater])
  useLayoutEffect(() => { probeRef.current = probe }, [probe])

  const refresh = useCallback(async () => {
    const gen = ++refreshGen.current
    clearTimeout(unreachableTimer.current)
    unreachableTimer.current = undefined

    const answer = await askWhoIsSignedIn(() => gen === refreshGen.current)
    if (gen !== refreshGen.current) return // superseded by a newer refresh
    if (answer) { await settle(answer.session, gen); return }
    // Retries exhausted on transient failures only. Preserve an existing
    // authenticated session — a real outage must never force a logout. A
    // cold load that never once reached the backend used to settle on
    // "unauthenticated" and send the person to a login form that could not
    // work either (#3787); it now stays "loading", reports `unreachable` (the
    // app shows "Crewship is restarting") and keeps trying.
    if (statusRef.current === "authenticated") return
    tryServerLater(gen)
  }, [settle, tryServerLater])

  useEffect(() => { retryDraftTransition.current = refresh }, [refresh])

  const retryNow = useCallback(() => {
    if (!unreachableTimer.current) return
    void probe(refreshGen.current)
  }, [probe])

  useEffect(() => {
    refresh()
  }, [refresh])

  // The network coming back is the moment to look again, not the next tick.
  useEffect(() => {
    if (!unreachable) return
    window.addEventListener("online", retryNow)
    return () => window.removeEventListener("online", retryNow)
  }, [unreachable, retryNow])

  useEffect(() => () => clearTimeout(unreachableTimer.current), [])

  // Hard-redirect to /login when apiFetch detects a terminal auth state
  // (refresh failed, session_revoked, etc). The BroadcastChannel echo
  // covers other tabs in the same browser. The redirect carries the
  // current path as ?redirect= so post-login can return the user to
  // where they were instead of dumping them on /.
  useEffect(() => {
    if (typeof window === "undefined") return

    // The generation this tab is leaving under. A handler returns while that
    // generation is still current; any newer refresh or settle bumps it and
    // re-arms both listeners, so no path can leave them stuck (#4714).
    let redirectingGen = -1
    // A pending unreachable-backend probe (timer or the online event) reuses
    // the current generation; left armed it could settle a live session under
    // the leaving handler's generation and keep both listeners disarmed.
    const cancelUnreachableProbe = () => { clearTimeout(unreachableTimer.current); unreachableTimer.current = undefined }
    // The session is over and this page was told to go to the login page. An unsaved edit makes the browser ask
    // first, and the person may stay: the page is hidden before that question and stays hidden, with its edit in
    // memory, until whoever signs in is known. Only a definite end gets here, never an outage.
    let left = false, stayed: ReturnType<typeof setTimeout> | undefined
    const leaveFor = async (url: string) => {
      if (sessionRef.current && window.location.pathname !== "/login") {
        const gen = refreshGen.current
        left = refusedRef.current = true
        document.documentElement.setAttribute(RETURN_CHECK, "")
        setReturned("asking")
        // The question stops the page as it is painted, so the hidden page has to be painted first.
        await new Promise<void>(resolve => { requestAnimationFrame(() => setTimeout(resolve, 0)); setTimeout(resolve, 100) })
        // Something newer came before the page could leave. It stays hidden and asks again who is signed in.
        if (gen !== refreshGen.current) {
          left = false
          if (!planned) { clearTimeout(nextAsk); nextAsk = setTimeout(() => void askWhoReturned(), 1000) }
          return
        }
        // Runs only when the page is still here.
        clearTimeout(stayed)
        stayed = setTimeout(() => {
          if (!left) return
          setReturned("signed-out")
          if (planned) return
          clearTimeout(nextAsk)
          nextAsk = setTimeout(() => void askWhoReturned(), sessionRetryPolicy.unreachableRetryMs)
        }, 1000)
      }
      window.location.replace(url)
    }
    const goLoginExpired = async (reason?: string) => {
      if (left || signingOut.current || redirectingGen === refreshGen.current) return
      // A path the app has no page for shows the not-found state, signed in
      // or not (app/(dashboard)/layout.tsx). The static-export backend serves
      // the dashboard there, whose first requests answer 401 for a visitor
      // without a session — that is not an expired session, and the login
      // page is not where an unknown link should lead.
      if (!isKnownAppPath(window.location.pathname)) return
      const gen = ++refreshGen.current
      redirectingGen = gen
      cancelUnreachableProbe()
      purgeOtherE2Recovery(null)
      try { await (admitted.current?.human ? preserveDraftsPatiently(null, () => gen === refreshGen.current) : admitWhenStorageAnswers(null, () => gen === refreshGen.current)) }
      catch { if (gen !== refreshGen.current) return; setDraftRecovery({ retry: async () => { if (redirectingGen === gen) redirectingGen = -1; await goLoginExpired(reason) } }); return }
      // Superseded by a newer refresh: this tab stays and, the generation
      // having moved, still follows a later sign-out or expiry (#4705).
      if (gen !== refreshGen.current) return
      // The ended session may be another tab's confirmed sign-out.
      await sweepSignOuts().catch(() => {})
      if (gen !== refreshGen.current) return
      const { pathname, search } = window.location
      const currentPath = pathname + search
      // no_credentials: the browser never had a session (or its cookies
      // were cleared) — send it to sign in without saying anything expired.
      // Otherwise the login page opens on its signed-out screen (#3787):
      // expired, or revoked elsewhere — and may say who was signed in and
      // that an unsent chat message is kept (lib/signed-out.ts).
      const kind = signedOutKind(reason)
      if (kind) rememberSignedOut(sessionRef.current?.user.email)
      const params = new URLSearchParams(kind ? { reason: kind } : {})
      // Don't append ?redirect for /login itself or unsafe absolute URLs.
      // The check uses pathname (not pathname+search) so /login?reason=expired
      // — the URL we're about to redirect TO — is recognised as the
      // login page even when it carries query params. Without this,
      // the user could end up bouncing /login → /login?redirect=/login?...
      if (pathname !== "/login" && currentPath.startsWith("/") && !currentPath.startsWith("//")) {
        params.set("redirect", currentPath)
      }
      await leaveFor(`/login?${params.toString()}`)
    }
    // Another tab says that a session ended, but not whose: it may be one this browser no longer uses. So this tab
    // asks about its own first. While the server cannot say, it stays; its next own request finds out.
    let endings = 0
    const checkEndedElsewhere = async (reason?: string) => {
      if (signingOut.current || redirectingGen === refreshGen.current || !isKnownAppPath(window.location.pathname)) return
      const ending = ++endings, gen = refreshGen.current
      const current = () => ending === endings && gen === refreshGen.current && !signingOut.current
      const latest = await askWhoIsSignedIn(current)
      if (!latest || !current()) return
      if (!latest.session) return goLoginExpired(reason)
      if (latest.session.user.id !== sessionRef.current?.user.id || latest.session.session_tag !== sessionRef.current.session_tag) await settle(latest.session, ++refreshGen.current)
    }
    const goLoginSignedOutElsewhere = async (human?: string) => {
      if (left || signingOut.current || redirectingGen === refreshGen.current) return
      const currentHuman = sessionRef.current?.user.id
      if (human && currentHuman && human !== currentHuman) return
      const gen = ++refreshGen.current
      redirectingGen = gen
      cancelUnreachableProbe()
      // A failed draft step still has to learn who is signed in: chat recovery
      // must leave with the person, whatever happens to the drafts.
      let preserved = true
      try { await preserveDraftsPatiently(null, () => gen === refreshGen.current) }
      catch { preserved = false }
      if (gen !== refreshGen.current) return
      // The sender deletes only its captured revisions with CAS. A delayed
      // message never authorizes deleting this tab's newer recovery rows; only the
      // sign-out intent stored with them does.
      const latest = await fetchSession(() => gen === refreshGen.current)
      if (gen !== refreshGen.current) return
      // Still signed in: the tab stays and keeps listening (#4705). The settle
      // keeps this generation, so leaving is disarmed explicitly.
      if (latest.kind === "settled" && latest.session) { redirectingGen = -1; await settle(latest.session, gen); return }
      purgeOtherE2Recovery(null)
      if (!preserved && !admitted.current?.human) {
        preserved = await admitWhenStorageAnswers(null, () => gen === refreshGen.current).then(() => true, () => false)
        if (gen !== refreshGen.current) return
      }
      if (!preserved) { setDraftRecovery({ retry: async () => { if (redirectingGen === gen) redirectingGen = -1; await goLoginSignedOutElsewhere(human) } }); return }
      await sweepSignOuts().catch(() => {})
      if (gen !== refreshGen.current) return
      await leaveFor(SIGNED_OUT_URL)
    }

    // A page kept in the browser's history shows what it showed when it was left, whoever signed in since.
    // Asking takes a generation of its own: an answer or a transition from before the return changes nothing any
    // more, and a newer one replaces this.
    let returns = 0
    let nextAsk: ReturnType<typeof setTimeout> | undefined
    // `mixed`: the server refused this page's session, so the two cookies may be of different sessions.
    // `owed`: no answer since the last refusal, so the question is asked even behind the draft question.
    // `planned`: a question is waiting for its time.
    let mixed = false, owed = false, planned = false
    let refusals = 0, askedAt = -Infinity
    const askWhoReturned = async () => {
      clearTimeout(nextAsk)
      planned = false
      if (!document.documentElement.hasAttribute(RETURN_CHECK) || recoveringRef.current && !owed) return
      const mine = ++returns, gen = ++refreshGen.current
      cancelUnreachableProbe()
      if (!left) setReturned("asking")
      // The two cookies can be of different sessions after a late answer. Renewing leaves one session or, when both
      // are live, none. Else the server could name one here, refuse over the other, and nobody could sign out.
      if (mixed) await refreshAnySession()
      const latest = gen === refreshGen.current ? await askWhoIsSignedIn(() => gen === refreshGen.current) : null
      if (gen === refreshGen.current) {
        if (latest) owed = false
        // The writers of a page that was leaving have stopped, so its own person gets it drawn anew.
        if (!left && latest?.session && latest.session.user.id === sessionRef.current?.user.id && latest.session.session_tag === sessionRef.current.session_tag) {
          mixed = false
          refusedRef.current = false
          setReturned(null)
          return
        }
        if (latest) { mixed = false; refusals = 0 }
        // Nobody is signed out by an outage, and nothing is shown before an answer.
        if (left && !latest?.session) setReturned("signed-out") // The browser's question is not repeated.
        else if (!latest) setReturned("unreachable")
        else if (!latest.session && isKnownAppPath(window.location.pathname)) await goLoginExpired()
        else { left = false; await settle(latest.session, gen) }
      }
      // Whatever replaced this answer may fail in turn, so it asks again for as long as the page is hidden.
      if (mine === returns) nextAsk = setTimeout(() => void askWhoReturned(), sessionRetryPolicy.unreachableRetryMs)
    }
    askAfterReturn.current = () => void askWhoReturned()
    const kept = (event: PageTransitionEvent) => { if (event.persisted && sessionRef.current) document.documentElement.setAttribute(RETURN_CHECK, "") }
    const back = (event: PageTransitionEvent) => { if (!event.persisted || !sessionRef.current) return; left = false; kept(event); void askWhoReturned() }
    // The server refused a request because the cookies hold another session. Hidden, not left: the editors keep
    // their last changes. A refusal takes a generation too, which ends every question, answer and transition under
    // way, up to the moment the page would be shown: all of them left before it. A new question always follows.
    const refused = () => {
      if (!sessionRef.current) return
      returns++
      refreshGen.current++
      cancelUnreachableProbe()
      mixed = owed = refusedRef.current = true
      document.documentElement.setAttribute(RETURN_CHECK, "")
      // A page that says it is signed out keeps offering to sign in until somebody has.
      if (!left) setReturned("asking")
      // It leaves after this refusal as well.
      if (planned) return
      // Only the questions are spaced out: at once, 1 s after the last one, and then twice as long each time.
      const longest = sessionRetryPolicy.unreachableRetryMs, since = Date.now() - askedAt
      if (since > longest) refusals = 0
      const wait = refusals === 0 ? 0 : Math.max(0, Math.min(longest, 1000 * 2 ** (refusals - 1)) - since)
      refusals++
      askedAt = Date.now() + wait
      clearTimeout(nextAsk)
      planned = true
      nextAsk = setTimeout(() => void askWhoReturned(), wait)
    }
    const releaseRefused = onRequestSessionChanged(refused)
    const online = () => void askWhoReturned()
    window.addEventListener("pagehide", kept)
    window.addEventListener("pageshow", back)
    window.addEventListener("online", online)

    const expiredHandler = (e: Event) => { void goLoginExpired((e as CustomEvent<{ reason?: string }>).detail?.reason) }
    window.addEventListener(AUTH_EVENT, expiredHandler)

    let channel: BroadcastChannel | null = null
    if (typeof BroadcastChannel !== "undefined") {
      try {
        channel = new BroadcastChannel(AUTH_CHANNEL)
        channel.onmessage = (ev) => {
          if (ev.data?.type === "session-expired") void checkEndedElsewhere(ev.data?.reason)
          else if (ev.data?.type === "signout") void goLoginSignedOutElsewhere(typeof ev.data.human === "string" ? ev.data.human : undefined)
        }
      } catch {
        channel = null
      }
    }

    return () => {
      window.removeEventListener(AUTH_EVENT, expiredHandler)
      returns++
      clearTimeout(nextAsk)
      clearTimeout(stayed)
      releaseRefused()
      window.removeEventListener("pagehide", kept)
      window.removeEventListener("pageshow", back)
      window.removeEventListener("online", online)
      channel?.close()
    }
  }, [settle])

  // A sign-in the browser did not keep has to end. Until the server confirms it, this browser may be signed in
  // without anybody having been told, so the page stays covered and offers to end exactly that sign-in again.
  const [withdrawal, setWithdrawal] = useState<{ again: (() => void) | null } | null>(null)
  const acceptSignIn = useCallback(async (attempt: SignInAttempt) => {
    let result = await keepSignIn(attempt)
    if (result === "kept") return true
    while (result === "unconfirmed") {
      await new Promise<void>(again => setWithdrawal({ again }))
      setWithdrawal({ again: null })
      if (await withdrawSignIn(attempt)) result = "withdrawn"
    }
    await refresh() // Somebody else may have signed in meanwhile.
    setWithdrawal(null)
    return false
  }, [refresh])

  const signIn = useCallback(async (email: string, password: string) => {
    const csrfToken = await fetchCsrfToken()
    if (!csrfToken) {
      return { ok: false, error: "Failed to get CSRF token" }
    }
    let attempt: SignInAttempt
    try { attempt = await beginSignIn() } catch (error) { return { ok: false, error: (error as Error).message } }

    try {
      const started = Date.now()
      const res = await serverFetch("/api/auth/callback/credentials", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ email, password, csrfToken, redirect: "false", sign_in: signInField(attempt) }),
      })

      if (!res.ok) {
        const data = await res.json().catch(() => null)
        if (data?.code === "sign_in_superseded" && Number.isSafeInteger(data.n)) {
          // The password is not sent again by itself: who is signed in may be somebody else.
          await settleSignIn(attempt, data.n).catch(() => {})
          return { ok: false, error: SIGN_IN_CHANGED, changed: true }
        }
        const error = data?.error ?? "Login failed"
        if (res.status !== 429) return { ok: false, error }
        // The sign-in limiter: the page words this one itself.
        const retryAfter = Number(res.headers?.get?.("Retry-After"))
        return { ok: false, error, status: 429, ...(retryAfter > 0 ? { retryAfter } : {}) }
      }

      const data = await res.json()
      if (data.error) {
        return { ok: false, error: SIGN_IN_ERRORS[data.error as string] ?? data.error }
      }

      if (!await acceptSignIn(attempt)) return { ok: false, error: SIGN_IN_NOT_KEPT }

      const gen = refreshGen.current + 1
      await refresh()
      // Only this answer proves a session newer than a sign-out; a session read
      // may have left before it and arrive after.
      const human = gen === refreshGen.current ? sessionRef.current?.user.id : undefined
      if (human) await clearSignOut(human, started).catch(() => {})
      return { ok: true }
    } catch {
      return { ok: false, error: "Network error" }
    }
  }, [refresh, acceptSignIn])

  const recoveryElement = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    if (!draftRecovery || !recoveryElement.current) return
    const mask = recoveryElement.current, hidden = new Set<HTMLElement>()
    // Portals live outside the React wrapper. Hide those DOM siblings too,
    // keeping their models mounted while capture is retried.
    const contain = () => {
      let current: HTMLElement = mask
      while (current.parentElement) {
        const parent = current.parentElement
        for (const sibling of parent.children) {
          if (sibling !== current && sibling instanceof HTMLElement && !sibling.inert) { sibling.inert = true; hidden.add(sibling) }
        }
        if (parent === document.body) break
        current = parent
      }
    }
    contain(); mask.focus({preventScroll:true})
    const observer = new MutationObserver(contain)
    observer.observe(document.body,{childList:true,subtree:true})
    return () => { observer.disconnect(); for (const element of hidden) element.inert = false }
  }, [draftRecovery])

  const signOut = useCallback(async (): Promise<boolean> => {
    // Gate the local reset on a successful (or already-expired) server
    // response. With revocation now enforced server-side, fanning out
    // "signed out" while the refresh chain is still active server-side
    // would leave every other tab thinking they're logged out while the
    // session keeps refreshing in the background. CodeRabbit flagged
    // this on PR #233.
    const signingOutHuman = sessionRef.current?.user.id, startingGeneration = refreshGen.current
    let capturedDocuments: Awaited<ReturnType<typeof captureDocumentDrafts>> = []
    let capturedArtifacts: Awaited<ReturnType<typeof captureArtifactDrafts>> = []
    let capturedLegacy: ReturnType<typeof captureLegacyLocalDrafts> = []
    try { if (signingOutHuman) [capturedDocuments, capturedArtifacts] = await Promise.all([captureDocumentDrafts(signingOutHuman), captureArtifactDrafts(signingOutHuman)]) }
    catch { /* No verified deletion snapshot: retain those encrypted copies. */ }
    if (sessionRef.current?.user.id !== signingOutHuman || refreshGen.current !== startingGeneration) return false
    try { if (signingOutHuman) capturedLegacy = captureLegacyLocalDrafts(signingOutHuman, true) } catch { return false }
    const discardDrafts = capturedDocuments.length + capturedArtifacts.length + capturedLegacy.length > 0
    if (discardDrafts && !(await confirmDraftDiscard())) return false
    if (sessionRef.current?.user.id !== signingOutHuman || refreshGen.current !== startingGeneration) return false
    for (;;) {
      // Revoking the session makes other tabs and in-flight requests report it
      // ended. That report is this sign-out, and must not cancel its erase.
      signingOut.current = true
      let acknowledged = false
      try {
        const res = await serverFetch("/api/auth/signout", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          credentials: "include",
        })
        // 401: the session had ended before the request landed.
        acknowledged = res.ok || res.status === 401
      } catch (error) {
        // The cookies are of another session; the page finds out whose.
        if (error instanceof SessionChangedError) { signingOut.current = false; return false }
      }
      if (sessionRef.current?.user.id !== signingOutHuman || refreshGen.current !== startingGeneration) { signingOut.current = false; return false }
      if (acknowledged) break
      // Local state stays: the session may be alive on the server.
      signingOut.current = false
      if (!(await askSignOutAgain())) return false
      if (sessionRef.current?.user.id !== signingOutHuman || refreshGen.current !== startingGeneration) return false
    }
    if (signingOutHuman) { forgetRoutineAttempts(signingOutHuman); sweepAskDrafts(signingOutHuman); forgetQueuedEdits(signingOutHuman) }
    const gen = ++refreshGen.current // An older session read must not revive a signed-out writer.
    purgeOtherE2Recovery(null)
    const finalize = async (): Promise<boolean> => {
      if (gen !== refreshGen.current) return false
      signingOut.current = true
      try {
        // Before anything is cleaned up: a tab still retiring reads this, however
        // this tab ends. The broadcast below only makes others look sooner.
        // A capture landing first is swept below; IndexedDB may hold this behind
        // a write in flight, which suspension itself has to finish.
        // The server already ended the session, so storage must not undo that here.
        const intent = discardDrafts && capturedDocuments.length ? recordSignOut(signingOutHuman!, capturedDocuments.map(row => row.root ?? row.revision).filter((root): root is string => Boolean(root))).catch(() => {}) : Promise.resolve()
        const [admission] = await Promise.all([preserveDraftsForIdentity(null), intent])
        if (gen !== refreshGen.current) return false
        if (discardDrafts) {
          await Promise.all([removeCapturedDocumentDrafts(capturedDocuments), sweepSignOuts().catch(() => {}), removeCapturedArtifactDrafts(capturedArtifacts)])
          removeCapturedLegacyLocalDrafts(capturedLegacy)
        }
        if (gen !== refreshGen.current) return false
        setRequestSessionTag(null, null)
        sessionRef.current = null; statusRef.current = "unauthenticated"
        admitted.current = { generation: admission, human: null }
        setPublicOrigin(null)
        setSession(null); setSignedOut(true); setStatus("unauthenticated"); setDraftAdmission(admission); setDraftRecovery(null)
        broadcastSignOut(signingOutHuman)
        return true
      } catch {
        if (gen !== refreshGen.current) return false
        setDraftRecovery({ retry: async () => { if (await finalize()) window.location.replace(SIGNED_OUT_URL) } })
        return false
      } finally {
        signingOut.current = false
      }
    }
    return finalize()
  }, [])

  return (
    <AuthContext value={{ session, status, signIn, acceptSignIn, signOut, signedOut, refresh, unreachable, retryNow }}>
      <div key={draftAdmission} inert={Boolean(draftRecovery || withdrawal)} aria-hidden={draftRecovery || withdrawal ? true : undefined} style={{ display: draftRecovery || withdrawal ? "none" : "contents" }}>{children}</div>
      {withdrawal && !draftRecovery && <section role="alert" className="fixed inset-0 z-[2147483647] flex items-center justify-center bg-background p-6"><div className="max-w-lg space-y-4"><h1 className="text-xl font-semibold">Your sign-in was not finished</h1><p>This browser did not keep your sign-in, and the server has not confirmed that it ended. Until it does, somebody using this browser may be signed in to your account.</p><button type="button" autoFocus disabled={!withdrawal.again} className="rounded-md bg-primary px-4 py-2 text-primary-foreground" onClick={() => withdrawal.again?.()}>{withdrawal.again ? "End that sign-in" : "Ending the sign-in…"}</button></div></section>}
      {returned === "unreachable" && !draftRecovery && <section {...{ [`${RETURN_CHECK}-notice`]: "" }} role="alert" className="fixed inset-0 z-[2147483647] flex items-center justify-center bg-background p-6"><div className="max-w-lg space-y-4"><h1 className="text-xl font-semibold">Crewship cannot be reached</h1><p>This page is shown again once it is known who is signed in. Keep this tab open: closing or reloading it drops anything not saved yet.</p><button type="button" className="rounded-md bg-primary px-4 py-2 text-primary-foreground" onClick={() => askAfterReturn.current()}>Try again</button></div></section>}
      {returned === "signed-out" && !draftRecovery && <section {...{ [`${RETURN_CHECK}-notice`]: "" }} role="alert" className="fixed inset-0 z-[2147483647] flex items-center justify-center bg-background p-6"><div className="max-w-lg space-y-4"><h1 className="text-xl font-semibold">You are signed out</h1><p>This page is hidden until you sign in again. Keep this tab open: closing or reloading it drops anything not saved yet. Signing in with another account can drop it too.</p><div className="flex flex-wrap items-center gap-4"><a href="/login" target="_blank" rel="noopener noreferrer" className="rounded-md bg-primary px-4 py-2 text-primary-foreground">Sign in in a new tab</a><button type="button" onClick={() => askAfterReturn.current()}>I have signed in</button></div></div></section>}
      {draftRecovery && <section {...{ [`${RETURN_CHECK}-notice`]: "" }} ref={recoveryElement} tabIndex={-1} onKeyDown={event => {
        event.stopPropagation()
        if (event.key !== "Tab") return
        const controls = Array.from(event.currentTarget.querySelectorAll<HTMLElement>("button:not(:disabled),a[href]"))
        if (!controls.length) { event.preventDefault(); return }
        const index = controls.indexOf(document.activeElement as HTMLElement)
        event.preventDefault(); controls[(index + (event.shiftKey ? -1 : 1) + controls.length) % controls.length].focus()
      }} role="alertdialog" aria-modal="true" aria-labelledby="draft-recovery-title" className="fixed inset-0 z-[2147483647] flex items-center justify-center bg-background p-6">{!session && siteDataBlocked()
        // Nobody is signed in here and nothing was edited; only the browser's setting is in the way.
        ? <div className="max-w-lg space-y-4"><h1 id="draft-recovery-title" className="text-xl font-semibold">Allow site data to sign in</h1><p>{SITE_DATA_BLOCKED}</p><button type="button" onClick={() => window.location.reload()}>Try again</button></div>
        : <div className="max-w-lg space-y-4"><h1 id="draft-recovery-title" className="text-xl font-semibold">Keep this tab open</h1><p>A local recovery check could not finish. Keep this tab open and retry before leaving or changing accounts. Any open editor remains in this tab.</p><p>You can sign in again in a new tab if needed.</p><div className="flex gap-4"><button type="button" disabled={draftRetrying} onClick={() => { setDraftRetrying(true); void draftRecovery.retry().catch(() => {}).finally(() => setDraftRetrying(false)) }}>{draftRetrying ? "Keeping changes…" : "Retry keeping my changes"}</button><a href="/login" target="_blank" rel="noopener noreferrer">Sign in in a new tab</a></div></div>}</section>}
    </AuthContext>
  )
}

/** Returns the full auth context (session, status, signIn, signOut, refresh). */
export function useAuth() {
  const ctx = useContext(AuthContext)
  if (!ctx) {
    throw new Error("useAuth must be used within an AuthProvider")
  }
  return ctx
}

/**
 * Session data when a provider is mounted, and null when one is not.
 *
 * The `useSession` below throws without a provider, which is right for
 * everything that cannot function without knowing who is signed in — a route
 * guard, a mutation, the sign-out button. It is wrong for DECORATION: the
 * transcript draws the reader's own face beside their messages, and a face
 * that throws takes the whole message down with it. Anything mounted outside
 * the dashboard tree (a test rendering one turn, an embedded surface) hit
 * exactly that.
 *
 * Same shape as `useRealtimeEventSafe` and `useRealtimeStatusSafe`, and for
 * the same reason: the tolerant variant is a deliberate, named choice at the
 * call site rather than a silent weakening of the strict one.
 */
export function useSessionSafe() {
  const ctx = useContext(AuthContext)
  return { data: ctx?.session ?? null, status: ctx?.status ?? "loading" }
}

/** Whether an AuthProvider is mounted — for chrome that shows account
 *  controls only inside the signed-in app (the sidebar's user row). */
export function useAuthAvailable(): boolean {
  return useContext(AuthContext) != null
}

/** Returns session data and auth status (drop-in replacement for next-auth useSession). */
export function useSession() {
  const { session, status } = useAuth()
  return { data: session, status }
}

/**
 * Whether the signed-in person administers the instance — the only thing that
 * shows the Admin console. null while the session is still loading, so a
 * caller can wait instead of redirecting on a guess.
 */
export function useIsInstanceAdmin(): boolean | null {
  const { data, status } = useSessionSafe()
  if (status === "loading") return null
  return data?.user.is_instance_admin ?? false
}
