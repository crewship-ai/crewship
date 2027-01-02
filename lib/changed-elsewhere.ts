// A save that says what it started from (`expected`) is refused when somebody
// changed the same thing meanwhile: 409, code "changed_elsewhere", with the
// fields that differ in `current`. Nothing was written.

/** The fields that differ and what they hold now, or null for any other answer. */
export async function readChangedElsewhere(res: Response): Promise<Record<string, unknown> | null> {
  if (res.status !== 409) return null
  const body: unknown = await res.clone().json().catch(() => null)
  if (typeof body !== "object" || body === null || (body as { code?: unknown }).code !== "changed_elsewhere") return null
  const current = (body as { current?: unknown }).current
  return typeof current === "object" && current !== null ? (current as Record<string, unknown>) : {}
}

/** Shown when no single field explains the refusal. */
export const CHANGED_ELSEWHERE = "Changed elsewhere. Save to keep your changes."

/** Shown under the field, whose typed text stays. */
export function changedElsewhereText(value: string): string {
  const now = value.trim()
  if (!now) return "Cleared elsewhere. Save to replace it."
  return `Changed elsewhere to “${now.length > 80 ? `${now.slice(0, 80).trimEnd()}…` : now}”. Save to replace it.`
}

const text = (v: unknown) => (typeof v === "string" ? v.trim() : JSON.stringify(v))

/**
 * A refresh under an open form. For each of `fields` the person has edited and
 * somebody else has changed, returns what it holds now; that is what the next
 * save replaces, so it is shown first. `own` are values this page wrote itself:
 * they come back with a refresh and are nobody else's change. Notices already
 * shown stay while the field is still edited.
 */
export function noticeAfterRefresh<T extends object>(
  shown: Partial<T>, before: T, now: T, next: T, fields: readonly (keyof T)[], own: readonly (Partial<T> | null | undefined)[] = [],
): Partial<T> {
  const out: Partial<T> = {}
  for (const k of fields) {
    // Edited means what it means to rebase, which keeps even an added space.
    if (JSON.stringify(now[k]) === JSON.stringify(before[k])) continue
    const theirs = text(next[k]) !== text(before[k]) && !own.some((o) => o && k in o && text(o[k]) === text(next[k]))
    if (theirs) out[k] = next[k]
    else if (k in shown) out[k] = shown[k]
  }
  return out
}

/** The notices to show: one goes away once the field holds the other value. */
export function visibleNotice<T extends object>(shown: Partial<T>, now: T): Partial<T> {
  return Object.fromEntries(Object.entries(shown).filter(([k, v]) => text(v) !== text(now[k as keyof T]))) as Partial<T>
}
