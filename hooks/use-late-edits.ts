"use client"

import { useCallback, useRef, useState } from "react"

/**
 * A form's fields stay open while it is being saved, so a person can go on
 * typing. The one rule for what happens then: a field belongs to the person
 * when it differs from what was sent. A save that lands may close or reset
 * only what it carried; the rest stays on screen as not saved yet. Putting the
 * old value back while the new one is being saved is an edit too, which is why
 * this compares with what was sent and not with what the form opened with.
 */

/** The fields that hold something else than what was sent. */
export function changedSince<T extends object>(sent: T, now: T): (keyof T)[] {
  const keys = [...new Set([...Object.keys(sent), ...Object.keys(now)])] as (keyof T)[]
  return keys.filter((k) => JSON.stringify(sent[k]) !== JSON.stringify(now[k]))
}

/**
 * A refresh under an open form: a field still as it was `before` takes the
 * `next` value, an edited one stays. A list named in `lists` is merged by what
 * was added to it and removed from it, so neither side's items get lost.
 */
export function rebase<T extends object>(before: T, now: T, next: T, lists: (keyof T)[] = []): T {
  const out = { ...next }
  for (const k of changedSince(before, now)) {
    if (!lists.includes(k)) { out[k] = now[k]; continue }
    const [was, mine, theirs] = [before[k], now[k], next[k]] as unknown as [unknown[], unknown[], unknown[]]
    const kept = theirs.filter((v) => mine.includes(v) || !was.includes(v))
    out[k] = [...kept, ...mine.filter((v) => !was.includes(v) && !kept.includes(v))] as T[keyof T]
  }
  return out
}

/**
 * Call `sending()` when a save starts; once it has answered, `changed()` lists
 * the fields edited in the meantime. `edited` says the same while the save is
 * still running, so that closing asks first even when the old value was put
 * back. It holds until `settled()`: call that once the server's state is known,
 * and when the form is opened anew.
 *
 *   const { sending, settled, edited } = useLateEdits({ name, cron })
 *   const { changed } = sending()
 *   await save()
 *   settled()
 *   if (changed().length === 0) close()
 */
export function useLateEdits<T extends object>(form: T) {
  const now = useRef(form)
  now.current = form
  const [last, setLast] = useState<T | null>(null)
  const sending = useCallback(() => {
    const sent = now.current
    setLast(sent)
    return { sent, changed: () => changedSince(sent, now.current) }
  }, [])
  const settled = useCallback(() => setLast(null), [])
  return { sending, settled, edited: last !== null && changedSince(last, form).length > 0 }
}
