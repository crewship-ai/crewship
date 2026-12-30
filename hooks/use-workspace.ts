"use client"

import { useCallback, useEffect, useSyncExternalStore } from "react"

import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { onWorkspaceRefused, setRequestSessionTag, setWorkspaceRequestAvailability, setWorkspaceRequestSession } from "@/lib/workspace-availability"
import { apiFetch } from "@/lib/api-fetch"

export interface WorkspaceData {
  currentUserAccessMode?: "trusted" | "restricted"
  /** Present on a restricted account's rows only (#2861): the session is
   *  behind the restricted allowlist, and these are the screens it may open. */
  restricted_session?: boolean
  restricted_surfaces?: string[]
  /** The workspace default look {style, knobs, accent, theme}, set by an
   *  OWNER/ADMIN (WSD-01). `{}` or absent: none. */
  appearance_default?: Record<string, unknown> | null
  pages_theme?: Partial<import("@/lib/pages/theme").PageTheme> | null
  id: string
  name: string
  slug: string
  /** "personal" for the one made at sign-up for its owner alone: shown as
   *  their personal account, apart from the workspaces. Older backends omit it. */
  kind?: "team" | "personal"
  /** Whose personal account it is (kind "personal" only). */
  personal_owner_id?: string | null
  /** The workspace's uploaded logo (#3005); null draws its initial. */
  logo_url?: string | null
  currentUserRole: string | null
  /** Resolved per-membership capability grants (#1034). Optional so
   *  a client talking to an older backend degrades to role-only
   *  gating instead of crashing. */
  currentUserCapabilities?: string[] | null
}

interface UseWorkspaceReturn {
  workspaceId: string | null
  workspaceUnavailable: boolean
  workspace: WorkspaceData | null
  workspaces: WorkspaceData[]
  role: string | null
  /** The caller's capability grants in the selected workspace, or
   *  null when unknown (older backend / not loaded yet). */
  capabilities: string[] | null
  loading: boolean
  /** The last load failed and no list is held: what the caller may reach is
   *  unknown. `useAccessMode` reads this as "still loading" (fail closed). */
  error: boolean
  setWorkspaceId: (id: string | null) => void
  /** Reads the list again. `automatic`: nobody asked for it, so while no list is held it keeps to the server's Retry-After. */
  refresh: (why?: { automatic?: boolean }) => Promise<void>
}

const STORAGE_KEY = "crewship.workspaceId"

interface Snapshot {
  workspaces: WorkspaceData[]
  currentId: string | null
  loading: boolean
  error: boolean
}

const INITIAL: Snapshot = { workspaces: [], currentId: null, loading: true, error: false }
let snapshot: Snapshot = INITIAL
let fetched = false
let directoryLoaded = false
let inflight: Promise<boolean> | null = null

const ssrSnapshot: Snapshot = INITIAL

const listeners = new Set<() => void>()

function emit() {
  for (const l of listeners) l()
}

function setSnapshot(next: Snapshot) {
  setWorkspaceRequestAvailability(next.currentId, !next.loading && !next.error && (!next.currentId || next.workspaces.some(w => w.id === next.currentId)))
  snapshot = next
  emit()
}

// Account-bound sessions never adopt another account’s browser selection.
function storageKey(): string {
  return sessionIdentity ? `${STORAGE_KEY}:${sessionIdentity}` : STORAGE_KEY
}

function readPersistedId(): string | null {
  if (typeof window === "undefined") return null
  try {
    return window.localStorage.getItem(storageKey())
  } catch {
    return null
  }
}

function persistId(id: string | null) {
  if (typeof window === "undefined") return
  try {
    if (id) window.localStorage.setItem(storageKey(), id)
    else window.localStorage.removeItem(storageKey())
  } catch {
    /* swallow quota / disabled-storage errors */
  }
}

/** One bad answer while the page opens is asked about again this soon. After these, useAccessModeWatcher asks each minute. */
const FIRST_LOAD_RETRY_MS = [2_000, 5_000, 15_000]
let firstLoadRetries = 0
let firstLoadRetry: ReturnType<typeof setTimeout> | undefined
/** A longer Retry-After counts as this long: without the list the app cannot be used, and a wrong date must not lock it. */
const LONGEST_WAIT_MS = 10 * 60_000
/** Before this moment nothing asks for a list that is still missing, except a person. */
let askAgainAt = 0

function cancelFirstLoadRetry() {
  clearTimeout(firstLoadRetry)
  firstLoadRetry = undefined
}

function resetFirstLoadRetry() {
  cancelFirstLoadRetry()
  firstLoadRetries = 0
  askAgainAt = 0
}

/** The server asked for time and no list is held. A held list is always read again: its access may have changed. */
function mustWait(): boolean {
  const left = askAgainAt - Date.now()
  // More than the longest wait means that the computer's clock was moved.
  return snapshot.error && left > 0 && left <= LONGEST_WAIT_MS
}

/** Waits at least `askedMs`, the time the server asked for. */
function retryFirstLoad(askedMs: number) {
  if (firstLoadRetries >= FIRST_LOAD_RETRY_MS.length) return
  const own = FIRST_LOAD_RETRY_MS[firstLoadRetries]
  // Up to a quarter later, so a server that is back is not asked by every open page at once.
  const wait = Math.max(own, askedMs) + own * Math.random() / 4
  firstLoadRetry = setTimeout(() => {
    firstLoadRetry = undefined
    // With no page left to show the list, nobody needs it.
    if (listeners.size === 0) return
    firstLoadRetries++
    void loadWorkspaces()
  }, wait)
}

/** Retry-After, a number of seconds or a date, in milliseconds from now, at most the longest wait; 0 when there is none. */
function retryAfterMs(res: Response): number {
  const value = res.headers?.get("Retry-After")?.trim()
  if (!value) return 0
  const wait = /^\d+$/.test(value) ? Number(value) * 1_000 : Date.parse(value) - Date.now()
  return wait > 0 ? Math.min(wait, LONGEST_WAIT_MS) : 0
}

/** A refusal is the server's own answer, and asking early again would not change it. */
function isRefusal({ status }: Response): boolean {
  return status >= 400 && status < 500 && status !== 408 && status !== 429
}

// A failed re-read keeps the list it already has: the session is the same
// session, and wiping the list would read as "no memberships" (and so as a
// trusted session) on a single 5xx. Only a cold load with nothing to keep
// settles on an empty, errored snapshot.
function failLoad(res?: Response) {
  if (snapshot.workspaces.length > 0) {
    if (snapshot.loading) setSnapshot({ ...snapshot, loading: false })
    return
  }
  const asked = res ? retryAfterMs(res) : 0
  askAgainAt = asked ? Date.now() + asked : 0
  // An attempt planned after an earlier answer no longer counts.
  cancelFirstLoadRetry()
  if (!res || !isRefusal(res)) retryFirstLoad(asked)
  setSnapshot({ workspaces: [], currentId: snapshot.currentId ?? readPersistedId(), loading: false, error: true })
}

let sessionIdentity: string | null | undefined
let storeGeneration = 0
let sessionHolds = 0
/** Ends the read of an account that is no longer the one signed in. */
let directoryRead: AbortController | null = null

/**
 * The shell calls this while it does not know yet who is signed in. A list read before that is dropped once the
 * account is known and read again, so the first read waits for {@link bindWorkspaceSession}. Returns the release.
 */
export function holdWorkspaceLoad(): () => void {
  sessionHolds++
  return () => { sessionHolds = Math.max(0, sessionHolds - 1) }
}

/** A new authenticated identity must load its own directory, never reuse rows. */
export function bindWorkspaceSession(userId: string | null) {
  if (sessionIdentity === userId) return
  sessionIdentity = userId
  directoryLoaded = false
  storeGeneration++
  resetFirstLoadRetry()
  directoryRead?.abort()
  inflight = null
  fetched = false
  setWorkspaceRequestSession(userId)
  setSnapshot({ workspaces: [], currentId: userId ? readPersistedId() : null, loading: userId !== null, error: false })
  if (userId) void loadWorkspaces()
}

function loadWorkspaces(): Promise<boolean> {
  if (inflight) return inflight
  if (sessionHolds > 0 && sessionIdentity === undefined) return Promise.resolve(false)
  // Background settings refresh must not unmount active Pages/forms.
  if (snapshot.workspaces.length === 0 && snapshot.currentId === null) setSnapshot({ ...snapshot, loading: true })
  const generation = storeGeneration
  const { signal } = (directoryRead = new AbortController())
  inflight = (async () => {
    try {
      const res = await apiFetch("/api/v1/workspaces", { signal, sessionIsCurrent: () => generation === storeGeneration })
      if (generation !== storeGeneration) return false
      if (!res.ok) {
        failLoad(res)
        return false
      }
      const data = (await res.json()) as WorkspaceData[]
      if (generation !== storeGeneration) return false
      // An answer that is not a list says nothing about memberships.
      if (!Array.isArray(data)) {
        failLoad()
        return false
      }
      let list = data
      // A guest's list says when it had to leave a workspace out. That is no
      // removal: keep the row already held for the one on the screen.
      if (res.headers?.get("X-Workspace-Directory-Complete") === "false" && !list.some(w => w.id === snapshot.currentId)) {
        const held = snapshot.workspaces.find(w => w.id === snapshot.currentId)
        if (held) list = [...list, held]
      }
      const persisted = readPersistedId()
      // A partial directory cannot distinguish outage from removal. Preserve
      // an explicit choice; absence requires retry or a guarded user selection.
      let legacy: string | null = null
      if (sessionIdentity && !persisted) {
        try { legacy = window.localStorage.getItem(STORAGE_KEY) } catch { /* unavailable storage */ }
      }
      // Migrate only a value in this authenticated account's fresh directory.
      const selected = snapshot.currentId ?? persisted ?? (list.some(w => w.id === legacy) ? legacy : null)
      // On a fresh login there is no workspace draft to preserve. A stale
      // account preference (e.g. removed membership) may safely recover.
      const next = !directoryLoaded && res.headers?.get("X-Workspace-Directory-Complete") === "true" && selected && !list.some(w => w.id === selected)
        ? list[0]?.id ?? null
        : selected ?? list[0]?.id ?? null
      directoryLoaded = true
      resetFirstLoadRetry()
      if (next && next !== persisted) persistId(next)
      if (legacy && next === legacy) {
        try { window.localStorage.removeItem(STORAGE_KEY) } catch { /* unavailable storage */ }
      }
      if (!next) persistId(null)
      // A periodic re-check (useAccessModeWatcher) usually returns exactly
      // what is held. Keeping the old snapshot then keeps every consumer's
      // `workspace` / `workspaces` identity stable, so nothing re-fetches
      // because a list was re-read.
      if (
        !snapshot.loading &&
        !snapshot.error &&
        snapshot.currentId === next &&
        JSON.stringify(snapshot.workspaces) === JSON.stringify(list)
      ) return true
      setSnapshot({ workspaces: list, currentId: next, loading: false, error: false })
      return true
    } catch {
      if (generation === storeGeneration) failLoad()
      return false
    } finally {
      if (generation === storeGeneration) {
        fetched = true
        inflight = null
      }
    }
  })()
  return inflight
}

let membershipCheck: Promise<void> | null = null
// A page refused as "not a member" asks for the list once, however many requests were refused together.
// Once the workspace is gone from it, nothing more is sent for it, so this cannot repeat itself.
onWorkspaceRefused(() => {
  if (membershipCheck) return
  membershipCheck = (async () => {
    // A read already under way may have started before the removal.
    if (inflight) await inflight
    if (!mustWait()) await loadWorkspaces()
  })().finally(() => { membershipCheck = null })
})

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}

function getSnapshot() {
  return snapshot
}

function getServerSnapshot() {
  return ssrSnapshot
}

/**
 * The selected workspace id, or null while nothing is selected yet.
 *
 * Read-only and, unlike {@link useWorkspace}, it does **not** trigger the
 * workspace load — it only subscribes, so it re-renders when whoever does own
 * the load finishes. That distinction matters for leaf presentational
 * components: `AgentAvatar` renders in ~30 places and needs the id purely to
 * scope a background write (#2196), and calling `useWorkspace()` there would
 * turn every avatar on the page into something that can fire
 * `GET /api/v1/workspaces`.
 *
 * Because it does not load, it reports null on any route that never mounts
 * the store. Every dashboard route does — `app/(dashboard)/layout.tsx` calls
 * `useWorkspace()` — but `/onboarding` does not, and it renders a real
 * agent's avatar. A caller in that position passes its own id through
 * `AgentAvatar`'s `workspaceId` prop rather than relying on this.
 */
export function useCurrentWorkspaceId(): string | null {
  return useSyncExternalStore(
    subscribe,
    () => snapshot.currentId,
    () => ssrSnapshot.currentId,
  )
}

/**
 * A document's address names its workspace, and the page follows the address:
 * left as it was, it took the person straight back to the workspace they had
 * just switched away from.
 */
function moveAddressTo(id: string | null) {
  if (typeof window === "undefined" || id === null) return
  const url = new URL(window.location.href)
  if (!url.searchParams.has("workspace_id") || url.searchParams.get("workspace_id") === id) return
  url.searchParams.set("workspace_id", id)
  // The router ignores an entry that carries its own marks, and useSearchParams
  // would keep naming the old workspace.
  const { __NA: _own, __PRIVATE_NEXTJS_INTERNALS_TREE: _tree, ...state } = (window.history.state ?? {}) as Record<string, unknown>
  window.history.replaceState(state, "", url)
}

function setWorkspaceId(id: string | null) {
  if (id !== null && !snapshot.workspaces.some((w) => w.id === id)) return
  if (snapshot.currentId === id) return
  // A surface holding unsaved work refuses here and asks the person itself,
  // then calls this again once they agree. Switching workspaces is not a
  // navigation and does not reload, so without this the editor was simply
  // re-keyed and typed edits vanished with no prompt.
  if (!navigationAllowed(() => setWorkspaceId(id))) return
  persistId(id)
  moveAddressTo(id)
  setSnapshot({ ...snapshot, currentId: id })
}

/** Use only the freshly loaded directory to identify a workspace after acceptance. */
export async function selectInvitedWorkspace(userId: string, id: string): Promise<WorkspaceData | null> {
  const alreadyBound = sessionIdentity === userId
  bindWorkspaceSession(userId)
  const generation = storeGeneration
  // A read already in flight for this account may predate the invitation.
  // Binding a new account starts its first read after acceptance.
  if (alreadyBound && inflight) await inflight
  if (generation !== storeGeneration) return null
  const loaded = await loadWorkspaces()
  if (!loaded || generation !== storeGeneration) return null
  const workspace = snapshot.workspaces.find(row => row.id === id)
  if (!workspace || snapshot.error) return null
  setWorkspaceId(id)
  return snapshot.currentId === id ? workspace : null
}

export function useWorkspace(): UseWorkspaceReturn {
  const state = useSyncExternalStore(subscribe, getSnapshot, getServerSnapshot)

  useEffect(() => {
    if (!fetched && !inflight) {
      void loadWorkspaces()
    }
  }, [])

  const refresh = useCallback(async (why?: { automatic?: boolean }) => {
    if (why?.automatic && mustWait()) return
    fetched = false
    await loadWorkspaces()
  }, [])

  const workspace = state.workspaces.find((w) => w.id === state.currentId) ?? null

  return {
    workspaceId: state.currentId,
    workspaceUnavailable: state.currentId !== null && workspace === null && !state.loading,
    workspace,
    workspaces: state.workspaces,
    role: workspace?.currentUserRole ?? null,
    capabilities: workspace?.currentUserCapabilities ?? null,
    loading: state.loading,
    error: state.error,
    setWorkspaceId,
    refresh,
  }
}

export function _resetWorkspaceStoreForTests() {
  sessionIdentity = undefined
  directoryLoaded = false
  storeGeneration++
  sessionHolds = 0
  resetFirstLoadRetry()
  directoryRead?.abort()
  setRequestSessionTag(null, null)
  setWorkspaceRequestSession(null)
  setWorkspaceRequestAvailability(null, true)
  snapshot = INITIAL
  fetched = false
  inflight = null
  settingsRefresh = null
  settingsRefreshWanted = false
  membershipCheck = null
  listeners.clear()
}

/** Read only: Pages reuse the workspace list already loaded by Studio. */
export function useWorkspacePagesTheme(workspaceId?: string) {
  return useSyncExternalStore(subscribe,
    () => snapshot.workspaces.find(w => w.id === workspaceId)?.pages_theme,
    () => undefined)
}
let settingsRefresh: Promise<void> | null = null
let settingsRefreshWanted = false
export function refreshWorkspaceSettings(): Promise<void> {
  settingsRefreshWanted = true
  if (settingsRefresh) return settingsRefresh
  settingsRefresh = (async () => {
    // An older request may have started before the mutation committed.
    if (inflight) await inflight
    // Coalesce bursts while guaranteeing a read after the latest invalidation.
    while (settingsRefreshWanted) {
      settingsRefreshWanted = false
      if (!mustWait()) await loadWorkspaces()
    }
  })().finally(() => { settingsRefresh = null })
  return settingsRefresh
}
