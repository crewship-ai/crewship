"use client"

import { createContext, useCallback, useContext, useLayoutEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from "react"
import { useLongWait } from "@/hooks/use-long-wait"
import { toast } from "@/lib/toast"
import { LOST_MS, LOST_TYPING, watchTyping, type LostTyping } from "./lost-typing"

export { refuseKey, wasRefused } from "./lost-typing"

/** Said while one document has gone, or takes no typing any more, and the next one is not there yet. */
export const HANDOVER_PAUSED = "Opening the document. Typing is paused."
export const HANDOVER_LOST = LOST_TYPING
export const CLICK_A_CELL = "Click a cell to type."
const HINT_MS = 4_000

type Mark = "arrived" | "paused"
const Marks = createContext<((mark: Mark, on: boolean) => void) | null>(null)
/** `moving`: another document is to take the place of this one. `off`: until it has, one line says so for everybody. */
const Quiet = createContext({ moving: false, off: false })

/** Whether a state of a document, `paused` or not, is left to that one line: a screen reader hears it once. */
export function useHandoverQuiet(paused = false): boolean {
  const { moving, off } = useContext(Quiet)
  return off || moving && paused
}

/** Whether this is a document of a panel whose line tells of lost typing. */
export const useInHandover = () => useContext(Marks) !== null

/** Drawn by a document that shows its own state now, whatever that is, also that it can't be opened. */
export function DocumentArrived() { useMark("arrived"); return null }
/** Drawn by a document that takes no typing because it is being left. */
export function DocumentPaused() { useMark("paused"); return null }
function useMark(mark: Mark) {
  const tell = useContext(Marks)
  // In the same paint as what it stands for, so the line never leaves a gap.
  useLayoutEffect(() => { tell?.(mark, true); return () => tell?.(mark, false) }, [tell, mark])
}

/** One change of documents, from the moment the next one was asked for. */
interface Move extends LostTyping {
  /** What was open when it began, by its opening: the same file opened again is another one. */
  from: string
  /** It took no typing since. */
  off: boolean
  unwatch: () => void
}

const HOST = "[data-v5-document-host]"
/**
 * One document takes the place of another in the panel. From the moment that takes no typing until the next one is in
 * sight and shows its own state, one line says that typing is paused, and what is typed meanwhile is told of once.
 *
 * What counts is only what is in sight now (`shown`, one opening of one document): a document that was passed over on the
 * way may still open or fail late, and changes nothing.
 */
export function useDocumentHandover({ scope, shown, plain, waiting, visible, pressed }: {
  /** The person and the chat. */
  scope: string
  shown: string | null
  /** What is shown is no editor, so there is nothing to wait for. */
  plain: boolean
  /** Something waits for the document that is shown to close. */
  waiting: boolean
  /** The panel is open, with its document in it. */
  visible: boolean
  /** The card or the link with which a person asked for a document last. Another one may be asked for on the way. */
  pressed: RefObject<Element | null>
}) {
  const [marks, setMarks] = useState<Record<string, { [mark in Mark]?: boolean }>>({})
  const mark = useCallback((id: string, name: Mark, on: boolean) => setMarks(now => {
    const { [id]: own, ...rest } = now, next = { ...own, [name]: on }
    return next.arrived || next.paused ? { ...rest, [id]: next } : rest
  }), [])
  const arrived = shown !== null && (plain || Boolean(marks[shown]?.arrived)), paused = shown !== null && Boolean(marks[shown]?.paused)
  const [off, setOff] = useState(false)
  const [hint, setHint] = useState(false)
  /** Everything that was said, or is about to be: it belongs to this chat. */
  const saying = useRef({ timers: new Set<ReturnType<typeof setTimeout>>(), toasts: new Set<string | number>() })
  const unsay = useCallback(() => { for (const id of saying.current.toasts) toast.dismiss(id); saying.current.toasts.clear() }, [])
  const hush = useCallback(() => { for (const timer of saying.current.timers) clearTimeout(timer); saying.current.timers.clear(); unsay() }, [unsay])
  const move = useRef<Move | null>(null), before = useRef({ scope, shown })
  useLayoutEffect(() => {
    const last = before.current
    before.current = { scope, shown }
    const end = () => { move.current?.unwatch(); move.current = null; pressed.current = null; setOff(false) }
    if (last.scope !== scope) {
      // Nothing of it is told in another chat.
      hush(); setHint(false); end()
      return
    }
    if (!move.current && visible && shown && (waiting || last.shown && last.shown !== shown)) {
      const started: Move = { from: last.shown ?? shown, off: false, lost: false, lostInside: false, unwatch: () => {} }
      started.unwatch = watchTyping(started, pressed, HOST)
      move.current = started
      setHint(false)
    }
    const now = move.current
    if (!now) return
    const there = shown === now.from
    if (visible && shown && (waiting || !there && !arrived)) {
      // It has arrived, and is itself to make room for the next one.
      if (!there && arrived) { now.from = shown; now.off = false }
      now.off ||= paused || shown !== now.from
      setOff(now.off)
      return
    }
    end()
    // After the keys pressed until now, and once the document that came has taken the keyboard, if it does.
    const { timers, toasts } = saying.current, timer = setTimeout(() => {
      timers.delete(timer)
      const click = visible && !there && document.activeElement?.matches(`${HOST} [data-testid=sheet-side-panel][data-can-edit=true] h2`) === true
      if (now.lost || now.lostInside && !there) {
        // A notice of its own, in the place of the one before: that one would only run out, and not be read out again.
        unsay()
        toasts.add(toast.info(click ? `${HANDOVER_LOST} ${CLICK_A_CELL}` : HANDOVER_LOST, { duration: LOST_MS }))
      } else if (click) setHint(true)
    })
    timers.add(timer)
  }, [scope, shown, waiting, visible, arrived, paused, pressed, hush, unsay])
  useLayoutEffect(() => () => { hush(); move.current?.unwatch(); move.current = null }, [hush])
  useLayoutEffect(() => {
    if (!hint) return
    const heading = document.activeElement, done = () => setHint(false), timer = setTimeout(done, HINT_MS)
    heading?.addEventListener("blur", done)
    return () => { clearTimeout(timer); heading?.removeEventListener("blur", done) }
  }, [hint])
  return { off, moving: waiting || off, hint, mark }
}

type Handover = ReturnType<typeof useDocumentHandover>

/** The documents of the panel, which leave to the one line what it says for them. */
export function HandoverDocuments({ of, children }: { of: Handover; children: ReactNode }) {
  const { moving, off } = of
  return <Quiet.Provider value={useMemo(() => ({ moving, off }), [moving, off])}>{children}</Quiet.Provider>
}

/** One opening of one document, which says how far it is. */
export function HandoverDocument({ of: { mark }, id, children }: { of: Handover; id: string; children: ReactNode }) {
  return <Marks.Provider value={useCallback((name: Mark, on: boolean) => mark(id, name, on), [mark, id])}>{children}</Marks.Provider>
}

/** Over the documents, so nothing under it moves. Always there: a screen reader says what appears in it. */
export function HandoverLine({ of: { off, hint } }: { of: Handover }) {
  const says = useLongWait(off)
  return <>
    <p role="status" data-testid="document-handover" className={says ? "pointer-events-none absolute inset-x-0 top-12 z-30 border-b bg-background px-3 py-1.5 text-xs text-muted-foreground" : "sr-only"}>{says ? HANDOVER_PAUSED : ""}</p>
    {hint && <p data-testid="document-handover-hint" className="pointer-events-none absolute inset-x-0 bottom-10 z-30 mx-auto w-fit !flex-none rounded-md border bg-popover px-3 py-1.5 text-xs text-muted-foreground shadow-sm">{CLICK_A_CELL}</p>}
  </>
}
