import { useCallback, useEffect, useRef, useState } from "react"
import { claimKeyboard } from "@/components/ui/confirm-host"
import { toast } from "@/lib/toast"
import type { NativeCraftHostStatus, NativeLeave } from "./native-craft-editor-host"

/** A key pressed just before leaving reaches the page as a message of the editor's frame, a moment later. */
export const REPORT_MS = 50
/** A realtime Sheet that finished leaving and is still here after this opens again: what was to take its place did not
 * come (another document stayed open, Back was refused), and it has no button to start editing. */
export const LEFT_STAYS_MS = 2_000
/**
 * How long the editor may leave the question open before the person is asked, and while a save is under way. An editor
 * that broke down never keeps the person in. Leaving reads the document out twice, before the save and after the editor
 * is locked, and the editor has 10 s for each: this comes after both, so a document that is only large is not asked
 * about. An editor that does not answer fails its first read after those 10 s, and the person is asked then. One the
 * browser does not draw has its reading time stopped, so there only this limit asks. `retiring`: it is being
 * locked and read out for the last time, which can't be taken back and ends by the editor's own deadlines.
 */
export const ANSWER_MS = { reading: 22_000, saving: 90_000, retiring: 25_000 }
/** From here on the wait is shown, so the press was heard: with a change almost at once, otherwise only a long one. */
export const NOTICE_MS = { changed: 150, unchanged: 1_000 }
const NOTICE = { reading: "Checking for unsaved changes…", saving: "Saving your changes…" }
/** Once the editor confirmed that nothing can be lost, it only gives its edit access back: no longer waited for. */
export const KEPT_MS = 100
/** Said wherever a document that is being left is still in sight, or something covers it, and takes no typing. */
export const TYPING_PAUSED = "Saving changes. Typing is paused."
/** Said from the moment a lost connection locks the document. It promises nothing about the access after the return. */
export const OFFLINE_PAUSED = "Offline. Typing is paused."
export const OFFLINE_PAUSED_KEPT = `${OFFLINE_PAUSED} Your earlier changes are kept in this browser.`
export const RECONNECTING = "Reconnecting…"
/** The state of a document that this person may no longer read, as every screen says it. */
export const ACCESS_REMOVED = "Access removed"
const STEP_MS = 20
/** Longer than the question takes to fade out: until then it takes the focus back. */
const KEEPS_MS = 500

type Status = Pick<NativeCraftHostStatus, "dirty" | "phase" | "editing" | "retiring" | "takesKeys"> | undefined

const unsaved = (status: Status) => Boolean(status && (status.dirty || status.phase === "saving"))

/**
 * Whether leaving has to ask the editor first. While it can be typed in, always: "nothing unsaved" is only what its
 * frame said last, and the last key or the cell still being typed in may not have been reported yet. The same while the
 * editor is read out after it lost its edit access, and before editing has started in a Sheet, which already keeps
 * what is typed.
 */
export const mayHoldWork = (status: Status) => unsaved(status) || Boolean(status?.editing || status?.retiring || status?.takesKeys)

/** Leave routines nobody waits for any more that have not ended yet, by the editor they belong to. */
const unfinished = new WeakMap<object, number>()
/** An earlier attempt to leave this editor (its leave routine) ran out of time and is still under way. */
export const stillLeaving = (editor: object | null | undefined) => Boolean(editor && unfinished.get(editor))

/**
 * Whether nobody knows how the last save ends, so the question must not call the changes unsaved. The one place that
 * decides it. `answer` is what `askEditorToLeave` said, `undefined` where the editor was not asked. A reason the editor
 * gave settles it; without one an attempt that is still under way does, and how its save stands: asked of the editor
 * itself where it can say, since `status` is only what was drawn last and a save refused just now is still "saving" there.
 */
export function saveUnknown(editor: object | null | undefined, answer: unknown, status: Status): boolean {
  if (answer === "late") return true
  const said = answer as { state?: unknown; reason?: unknown } | null | undefined
  if (said?.state === "unsaved") return said.reason === "save-unconfirmed"
  const phase = (editor as NativeLeave<unknown> | null | undefined)?.savePhase?.() ?? status?.phase
  return stillLeaving(editor) || phase === "saving" || phase === "uncertain"
}

const wait = (ms: number) => new Promise<"late">(resolve => setTimeout(() => resolve("late"), ms))

/**
 * Runs the editor's leave routine, which reads the document out of the editor itself and saves what is new. Resolves
 * its answer; `null` when it failed and "late" when it did not answer in time (what it sent may still be saved), so
 * the person has to be asked; and "kept" when the
 * routine confirmed that nothing can be lost any more, and only giving back the edit access takes longer.
 *
 * A routine that is no longer waited for is told so (`staying`): it must not save and lock the editor behind the back
 * of a person who chose to stay.
 *
 * `editor` is what stands for the editor when `leave` is not its own leave routine. `dropped`: the person goes back to
 * the document before the answer. The routine is told at once and nobody is asked: "late".
 *
 * When the person may have to stay, the focus is back where it was before the routine took it.
 */
export async function askEditorToLeave<T>(leave: (kept: () => void, staying: AbortSignal) => Promise<T> | undefined, status: () => Status, stays: (answer: T | undefined) => boolean, editor: object | null = leave, dropped?: AbortSignal): Promise<T | "kept" | "late" | null | undefined> {
  const from = document.activeElement
  const back = () => { if (from instanceof HTMLElement && from.isConnected) from.focus({ preventScroll: true }) }
  if (!unsaved(status())) await wait(REPORT_MS)
  let kept = false
  const staying = new AbortController()
  const giveUp = () => staying.abort()
  if (dropped?.aborted) giveUp()
  dropped?.addEventListener("abort", giveUp)
  const asked = (async () => leave(() => { kept = true }, staying.signal))().catch(() => null)
  /** Nobody waits for the routine any more: until it ends, how its save ends is not known. */
  const left = () => {
    if (!editor) return
    const count = (by: number) => unfinished.set(editor, (unfinished.get(editor) ?? 0) + by)
    count(1)
    void asked.then(() => count(-1))
  }
  const changed = unsaved(status())
  let state: keyof typeof ANSWER_MS | "kept" | undefined, shown: string | number | undefined, said = "", total = 0
  // Counted from the last change of state: a save that begins has its own time.
  try {
    for (let waited = 0; ; waited += STEP_MS, total += STEP_MS) {
      const answer = await Promise.race([asked, wait(STEP_MS)])
      if (dropped?.aborted) { left(); return "late" }
      if (answer !== "late") {
        if (answer === null || stays(answer as T | undefined)) back()
        return answer as T | null | undefined
      }
      // An editor that is locked and reports nothing unsaved may still be being read out: only its own word counts.
      const next = kept ? "kept" : status()?.retiring ? "retiring" : status()?.phase === "saving" ? "saving" : "reading"
      if (next !== state) { state = next; waited = 0 }
      if (next === "kept") { if (waited >= KEPT_MS) return "kept"; continue }
      if (waited >= ANSWER_MS[next]) {
        left(); staying.abort(); back(); return "late"
      }
      const says = NOTICE[changed || unsaved(status()) ? "saving" : "reading"]
      if (total >= NOTICE_MS[changed ? "changed" : "unchanged"] && says !== said) { said = says; shown = toast.loading(says, shown === undefined ? undefined : { id: shown }) }
    }
  } finally { dropped?.removeEventListener("abort", giveUp); if (shown !== undefined) toast.dismiss(shown) }
}

/** How long the editor may take to give the edit access back before the keyboard stays where it is. */
export const BACK_TO_TYPING_MS = 25_000
/** Where the keyboard is after it was put into the document. "locked": the document can't be typed in now, or isn't seen.
 * "gone": nor will it be until the person asks for it again. */
export type EditorFocus = "document" | "elsewhere" | "locked" | "gone"
const NOT_YET = "You can’t type yet. Getting your edit access back…"

/** Puts the keyboard into the document, and tells where it is then. */
export type FocusEditor = (() => EditorFocus) & {
  /** Whether a press that reached the page was on the document, which was locked or still under the closing question. */
  meant?: (press: MouseEvent) => boolean
  /** Whether this is the document itself or its place on the page. */
  holds?: (at: Element) => boolean
  /** Something was typed before the document took it: the editor says so. */
  missed?: () => void
}

/** The same way back to the document, taken only while that is in sight: never into one that something covers. */
export const whileInSight = (focusEditor: FocusEditor | undefined, inSight: () => boolean): FocusEditor | undefined =>
  focusEditor && Object.assign(() => inSight() ? focusEditor() : "elsewhere" as const, {
    meant: (press: MouseEvent) => inSight() && Boolean(focusEditor.meant?.(press)), holds: focusEditor.holds, missed: focusEditor.missed,
  })

/** A key that would have changed the document. */
const types = (event: KeyboardEvent) => !event.ctrlKey && !event.metaKey && !event.altKey && (event.key.length === 1 || event.key === "Enter" || event.key === "Backspace" || event.key === "Delete")
const QUESTION = "[role=alertdialog]"

/**
 * The person chose to keep editing: once the document can be typed in, the next key belongs to it, not to the link or
 * button they were about to leave with. The question holds the focus until it is gone, and the editor may still be
 * getting its edit access back, so this goes on until the document has kept the keyboard for a moment. A wait is said.
 * A press on the document meanwhile asks for the same. The question lies over it until it has faded out, so the press
 * reaches only the page. What is typed until then is not entered later, and the person is told once.
 * Whatever else has the keyboard meanwhile keeps it, however it got there: a button a screen reader went to, a menu,
 * another question. The waiting ends there, and its keys are its own. A press elsewhere ends it too. A page that was put
 * away is left as it is: its timers stop, and what the person returns to is not theirs to type in before the access is
 * checked again.
 */
export function keepTyping(focusEditor: FocusEditor | undefined): void {
  if (!focusEditor) return
  // The clock, not a count of ticks: a paused page's ticks come late.
  const began = performance.now(), release = claimKeyboard(), before = document.activeElement
  /** The question that was just answered. It may be drawn as open for a moment yet, and be asked anew later. */
  let asked = before?.closest<HTMLElement>(QUESTION) ?? null
  /** What had the keyboard when the person chose to stay, until it is somewhere else. */
  let from = before, own: Element | null = null
  const closes = (question: HTMLElement) => {
    const closed = question.dataset.state === "closed"
    if (closed && question === asked) asked = null
    return closed || question === asked
  }
  /** Nothing of the page has the keyboard: only the document's own place, or the question that is fading out. */
  const nobodys = (at: Element | null) => {
    if (!at || at.matches("html, body") || focusEditor.holds?.(at)) return true
    const question = at.closest<HTMLElement>(QUESTION)
    return question !== null && closes(question)
  }
  let since: number | undefined, shown: string | number | undefined, lost = false
  const stop = (giveBack = false) => {
    clearInterval(timer); release(giveBack)
    if (shown !== undefined) toast.dismiss(shown)
    document.removeEventListener("pointerdown", pressed, true); window.removeEventListener("keydown", moves, true); document.removeEventListener("visibilitychange", away)
    if (lost) focusEditor.missed?.()
  }
  const pressed = (event: MouseEvent) => { if (!focusEditor.meant?.(event)) stop() }
  // Tab goes on from where the person was.
  const moves = (event: KeyboardEvent) => {
    // The editor itself took note of it.
    if (event.defaultPrevented) return
    if (event.target instanceof Element && !nobodys(event.target)) { stop(); return }
    if (types(event)) {
      // The key that answered the question, held down, is no typing.
      if (!event.repeat) lost = true
      event.preventDefault(); event.stopPropagation(); return
    }
    if (event.key === "Tab" || event.key === "Enter" || event.key === "Escape") stop(event.key === "Tab")
  }
  const away = () => { if (document.visibilityState !== "visible") stop() }
  const attempt = () => {
    const now = performance.now()
    if (now - began >= BACK_TO_TYPING_MS || document.visibilityState !== "visible") { stop(); return }
    const at = document.activeElement
    if (at !== from) from = null
    if (at !== from && at !== own && !nobodys(at)) { stop(); return }
    const focus = focusEditor()
    if (focus === "gone") { stop(); return }
    if (focus === "document") own = document.activeElement
    if (focus !== "locked" && shown !== undefined) { toast.dismiss(shown); shown = undefined }
    if (focus === "locked" && shown === undefined && now - began >= NOTICE_MS.changed) shown = toast.loading(NOT_YET)
    if (focus !== "document") since = undefined
    else if (now - (since ??= now) >= KEEPS_MS) stop()
  }
  const timer = setInterval(attempt, STEP_MS)
  document.addEventListener("pointerdown", pressed, true)
  window.addEventListener("keydown", moves, true)
  document.addEventListener("visibilitychange", away)
  attempt()
}

/**
 * Asks the editor, and the person when that did not settle it. `leaving` meanwhile: the guard stays up for that long,
 * whatever the editor reports, so a second press does not leave past the question. An editor that is gone by then
 * asks nobody.
 */
export function useLeaving(askEditor: () => Promise<{ leaves: boolean; ask: () => Promise<boolean> }>): [leave: () => Promise<boolean>, leaving: boolean] {
  const [leaving, setLeaving] = useState(false)
  const mounted = useRef(false)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  return [useCallback(async () => {
    setLeaving(true)
    try {
      const { leaves, ask } = await askEditor()
      return leaves || mounted.current && await ask()
    } finally { setLeaving(false) }
  }, [askEditor]), leaving]
}
