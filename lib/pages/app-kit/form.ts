import { randomUUIDv4 } from "@/lib/random-id"
import type { App, AppBlock, FormBlock, FormField } from "./check"
import type { AppLanguage } from "./language"

/*
 * What is typed into a form of an App. The server owns every rule about the
 * answers (internal/artifacts/appkit/form.go) and says what is wrong with
 * them; here they only get the type their field has.
 */

/**
 * What is typed so far, by field name. The key stays until these answers are
 * saved, so sending them again adds nothing. `uncertain`: an answer of the
 * server was lost, so nobody knows whether they are saved.
 */
export interface Draft { key: string; uncertain?: boolean; values: Readonly<Record<string, string>> }
export interface FormProblem { field: string; code: string; limit?: number }
export type Sent = { saved: true } | { saved: false; problems: FormProblem[]; reason: "answers" | "empty" | "changed" | "wait" | "full" | "long" | "denied" | "unknown" }
export type Removed = "removed" | "changed" | "version" | "refreshing" | "failed"

// Outside React: new data, a new version or another screen must not take away
// what somebody typed. Nothing is written to the browser's storage.
const drafts = new Map<string, Draft>()
const listeners = new Set<() => void>()
const changed = () => listeners.forEach(tell => tell())
export const onDrafts = (tell: () => void) => { listeners.add(tell); return () => { listeners.delete(tell) } }
export const forgetDrafts = () => { drafts.clear(); changed() }

/** A member and the App in front of them. It stays when there is a new version. */
export const memberPlace = (user: string, workspaceId: string, pageId: string) => JSON.stringify([user, workspaceId, pageId])
/** `place` is the App and who is looking at it. */
export const draftId = (place: string, form: string) => JSON.stringify([place, form])
export const newDraft = (): Draft => ({ key: randomUUIDv4(), values: {} })
export const draftOf = (id: string): Draft => drafts.get(id) ?? newDraft()
export const keepDraft = (id: string, draft: Draft) => { drafts.set(id, draft); changed() }
/** Forgets the draft that was saved, and not one typed since. */
export const dropDraft = (id: string, saved: Draft) => { if (drafts.get(id) !== saved) return; drafts.delete(id); changed() }

/** What is written in a field, which may be called `constructor`. An option that a new version no longer has is no answer. */
export function writtenIn(draft: Draft, field: FormField): string {
  const written = Object.hasOwn(draft.values, field.name) ? draft.values[field.name] : ""
  return field.kind === "choice" && !field.options?.includes(written) ? "" : written
}

function formsIn(blocks: readonly AppBlock[]): FormBlock[] {
  return blocks.flatMap(block => block.type === "form" ? [block]
    : block.type === "section" ? formsIn(block.blocks)
    : block.type === "columns" ? block.columns.flatMap(column => formsIn(column.blocks))
    : block.type === "tabs" ? block.tabs.flatMap(tab => formsIn(tab.blocks)) : [])
}
/** Whether a form of this App has something typed that is not saved yet. */
export const typedIn = (place: string, app: App): boolean => app.screens.some(screen => formsIn(screen.blocks).some(form => {
  const draft = drafts.get(draftId(place, form.id))
  return draft !== undefined && form.fields.some(field => writtenIn(draft, field).trim() !== "")
}))

/** An answer as the server reads it. What does not fit goes as it was written, for the server to refuse. */
export function answer(field: FormField, written: string, lang: AppLanguage): string | number | boolean | undefined {
  if (!written.trim()) return undefined
  if (field.kind === "yes_no") return written === "yes" ? true : written === "no" ? false : undefined
  if (field.kind !== "number") return written
  const digits = written.trim().replace(/[\s\u00a0\u202f]/g, "").replace(/^\u2212/, "-")
  // The mark that separates thousands in one language is the decimal one in the other, so it is never guessed.
  const valid = lang === "cs" ? /^[+-]?\d+(?:,\d+)?$/ : /^[+-]?\d+(?:\.\d+)?$/
  const number = valid.test(digits) ? Number(digits.replace(",", ".")) : NaN
  return Number.isFinite(number) ? number : written
}
