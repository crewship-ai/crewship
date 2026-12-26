"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"

import { UnconfirmedWrite } from "@/lib/uncertain-write"

/**
 * useDirtyForm — baseline/draft tracking for any card that edits typed-in
 * values (text, numbers, selects) and commits them with an explicit Save.
 *
 * Extracted from crew-policy-controls, which grew this shape by hand
 * (pending state → `dirty` → a footer that only appears when there is
 * something to save → "Saving…" → audit reason). Every card that wants the
 * same behaviour was reimplementing it, so it now lives here and pairs with
 * <SaveFooter/>.
 *
 * Not for atomic controls. A switch, a file upload or a delete commits on
 * the spot and confirms with a toast — putting them behind a Save button is
 * worse than leaving them alone.
 *
 * ```tsx
 * const form = useDirtyForm({ name: org.name, slug: org.slug })
 * <Input value={form.draft.name} onChange={e => form.set("name", e.target.value)} />
 * <SaveFooter
 *   dirty={form.isDirty} status={form.status} error={form.error}
 *   onCancel={form.reset}
 *   onSave={() => form.submit(async (d, changed) => { ...PATCH `changed`...; return saved })}
 * />
 * ```
 */

export type SaveStatus = "idle" | "saving" | "saved" | "error"

export interface DirtyForm<T> {
  /** Current edited values. Render inputs from this, never from the baseline. */
  draft: T
  /** True when `draft` differs from the baseline on at least one key. */
  isDirty: boolean
  /** How many keys differ from the baseline — the page save bar's count. */
  dirtyCount: number
  set: <K extends keyof T>(key: K, value: T[K]) => void
  patch: (values: Partial<T>) => void
  /** Throw the draft away and return to the baseline. */
  reset: () => void
  status: SaveStatus
  /** Message from the last failed submit, cleared on the next edit. */
  error: string | null
  /**
   * Run `save` with the current draft. On success the draft becomes the new
   * baseline (so the form goes clean) and `status` shows "saved" briefly. On
   * failure the draft is kept intact — a failed write must never silently
   * undo what someone typed.
   *
   * `changed` holds only the fields the person changed. Send those: the others
   * are as old as the page, and writing them back undoes what somebody else
   * saved since. For the same reason `save` may return what the server now
   * holds. Those values are taken over, except in a field edited while the save
   * was running. An `UnconfirmedWrite` keeps its fields to be sent again, also
   * when the old value was typed back.
   */
  submit: (save: (draft: T, changed: Partial<T>) => Promise<Partial<T> | void>) => Promise<void>
}

interface Options {
  /** How long "saved" shows before the footer collapses. */
  savedMs?: number
}

function shallowEqual<T extends Record<string, unknown>>(a: T, b: T): boolean {
  const keys = Object.keys(a) as (keyof T)[]
  if (keys.length !== Object.keys(b).length) return false
  return keys.every((k) => Object.is(a[k], b[k]))
}

export function useDirtyForm<T extends Record<string, unknown>>(
  baseline: T,
  { savedMs = 2000 }: Options = {},
): DirtyForm<T> {
  // One state, so whether the form is clean is decided on the values an update
  // meets, not on those of an earlier render.
  const [{ committed, draft }, setForm] = useState<{ committed: T; draft: T }>({ committed: baseline, draft: baseline })
  const [status, setStatus] = useState<SaveStatus>("idle")
  const [error, setError] = useState<string | null>(null)
  // Fields of a save nobody knows the outcome of: the server may hold either value.
  const [unsure, setUnsure] = useState<readonly (keyof T)[]>([])

  const changed = useMemo(() => {
    const keys = Object.keys(draft) as (keyof T)[]
    return keys.filter((k) => !Object.is(draft[k], committed[k]) || unsure.includes(k))
  }, [draft, committed, unsure])
  const isDirty = changed.length > 0
  const dirtyCount = changed.length

  // Refs the async submit path reads, so it never closes over stale values
  // and never touches state after the card unmounts.
  const draftRef = useRef(draft)
  draftRef.current = draft
  const changedRef = useRef(changed)
  changedRef.current = changed
  const inFlight = useRef(false)
  const alive = useRef(true)
  const savedTimer = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(() => {
    alive.current = true
    return () => {
      alive.current = false
      if (savedTimer.current) clearTimeout(savedTimer.current)
    }
  }, [])

  // The baseline is server state and can refetch mid-edit. Adopt it while the
  // form is clean; once the user has typed something, their draft wins until
  // they save or cancel — losing half-typed input to a background poll is the
  // worst outcome available here.
  //
  // This runs after paint, so an edit can already be queued before it: the
  // first click on a card that has just appeared was lost that way.
  useEffect(() => {
    setForm((f) => (shallowEqual(f.draft, f.committed) ? { committed: baseline, draft: baseline } : f))
    // Compare by value: callers routinely pass a fresh object literal built
    // from props, which would re-fire this on every render by identity.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [JSON.stringify(baseline)])

  const clearStaleError = useCallback(() => {
    setStatus((s) => (s === "error" ? "idle" : s))
    setError((e) => (e === null ? e : null))
  }, [])

  const set = useCallback<DirtyForm<T>["set"]>((key, value) => {
    clearStaleError()
    setForm((f) => ({ ...f, draft: { ...f.draft, [key]: value } }))
  }, [clearStaleError])

  const patch = useCallback<DirtyForm<T>["patch"]>((values) => {
    clearStaleError()
    setForm((f) => ({ ...f, draft: { ...f.draft, ...values } }))
  }, [clearStaleError])

  const reset = useCallback(() => {
    setForm((f) => ({ ...f, draft: f.committed }))
    setUnsure([])
    setStatus("idle")
    setError(null)
  }, [])

  const submit = useCallback<DirtyForm<T>["submit"]>(async (save) => {
    // Double-clicking Save must not issue two writes.
    if (inFlight.current) return
    inFlight.current = true
    setStatus("saving")
    setError(null)

    const sent = draftRef.current
    const keys = changedRef.current
    try {
      const saved = await save(sent, Object.fromEntries(keys.map((k) => [k, sent[k]])) as Partial<T>)
      if (!alive.current) return
      // Rebase rather than refetch: the values we just wrote are authoritative
      // until the parent's own query refreshes.
      const now = { ...sent, ...saved }
      setForm((f) => {
        const draft = { ...now }
        for (const k of Object.keys(f.draft) as (keyof T)[]) if (!Object.is(f.draft[k], sent[k])) draft[k] = f.draft[k]
        return { committed: now, draft }
      })
      setUnsure([])
      setStatus("saved")
      if (savedTimer.current) clearTimeout(savedTimer.current)
      savedTimer.current = setTimeout(() => {
        if (alive.current) setStatus("idle")
      }, savedMs)
    } catch (e) {
      if (!alive.current) return
      if (e instanceof UnconfirmedWrite) setUnsure(keys)
      setStatus("error")
      setError(e instanceof Error ? e.message : "Save failed")
    } finally {
      inFlight.current = false
    }
  }, [savedMs])

  return { draft, isDirty, dirtyCount, set, patch, reset, status, error, submit }
}
