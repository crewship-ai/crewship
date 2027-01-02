"use client"

import { useCallback, useEffect, useRef, type RefObject } from "react"
import { useSessionSafe } from "@/hooks/use-auth"
import { toast } from "@/lib/toast"

export const LOST_TYPING = "What you typed while typing was paused was not entered."
export const LOST_MS = 8_000

/** What takes keys itself, or is moved through with them. */
const OWN_KEYS = "input,textarea,select,[contenteditable]:not([contenteditable=false]),[role=textbox],[role=searchbox],[role=combobox],[role=dialog],[role=alertdialog],[role=menu],[role=menubar],[role=listbox],[role=grid],[role=tree],[role=tablist],[role=slider],[role=separator]"

/** Whether a key pressed here was meant for a document: on the page, on what was pressed, or on an empty place of `host`. */
function meantForDocument(at: EventTarget | null, pressed: Element | null, host: string): boolean {
  if (!(at instanceof Element)) return false
  if (at.matches("html, body")) return true
  if (at.closest(OWN_KEYS)) return false
  return at === pressed || Boolean(at.closest(host)) && !at.closest("button, a[href]")
}

/** A key that writes a character. A dead key alone, an accent still being composed and a space on the page write none. */
function writes(event: KeyboardEvent): boolean {
  if (event.isComposing || event.repeat || event.key === " " || [...event.key].length !== 1) return false
  return !event.metaKey && (event.getModifierState("AltGraph") || !event.ctrlKey && !event.altKey)
}

const refused = new WeakSet<Event>()
/** For a document that is locked: the key reaches nothing else, and the document tells of it once it can be typed in. */
export function refuseKey(event: KeyboardEvent) {
  refused.add(event)
  event.preventDefault(); event.stopPropagation()
}
/** Tells a key that a locked document refused from one that a shortcut used. */
export const wasRefused = (event: Event) => refused.has(event)

export interface LostTyping {
  lost: boolean
  /** Typed into the locked document, which tells of it itself, unless it goes. */
  lostInside: boolean
}

/** Only whether something was typed is kept, never what. Nothing is stopped or entered later, and no focus moves. */
export function watchTyping(into: LostTyping, pressed: RefObject<Element | null>, host: string): () => void {
  const note = (event: Event) => {
    if (!meantForDocument(event.target, pressed.current, host)) return
    // Once every listener had it: a key that something used, as a shortcut does, is not lost.
    setTimeout(() => {
      if (wasRefused(event)) into.lostInside = true
      else if (!event.defaultPrevented) into.lost = true
    })
  }
  const typed = (event: KeyboardEvent) => { if (writes(event)) note(event) }
  // Called off, a composition ends with nothing in it.
  const composed = (event: CompositionEvent) => { if (event.data) note(event) }
  window.addEventListener("keydown", typed, true)
  window.addEventListener("compositionend", composed, true)
  return () => { window.removeEventListener("keydown", typed, true); window.removeEventListener("compositionend", composed, true) }
}

/** The notice on the page the person went to. It outlives the document, so nothing of that takes it back. */
let told: { id: string | number; watch: ReturnType<typeof setInterval> } | undefined
/** The place in the history: a page that only completes its own address stays at the same one. */
const place = () => `${window.history.state?.__crewshipHistoryIndex ?? ""} ${window.location.pathname}`
const MOVED_MS = 200

function takeBack() {
  if (!told) return
  clearInterval(told.watch); toast.dismiss(told.id)
  told = undefined
}

function tell() {
  takeBack()
  const at = place(), until = performance.now() + LOST_MS
  const id = toast.info(LOST_TYPING, { duration: LOST_MS })
  told = { id, watch: setInterval(() => {
    if (place() !== at) takeBack()
    // It has run out by itself, unless it is being pointed at.
    else if (performance.now() >= until && !toast.getToasts().some(shown => shown.id === id)) takeBack()
  }, MOVED_MS) }
}

/** Counts the people signed in here: what one of them typed is not told to the next. */
let person = 0

/** Once for the whole application: whoever signs out, or another person, does not find the notice of the one before. */
export function LostTypingOwner() {
  const id = useSessionSafe().data?.user?.id
  useEffect(() => () => { person++; takeBack() }, [id])
  return null
}

/**
 * For a document that fills a page. While it is being left it takes no typing, and once it is gone it can't tell of
 * what was typed meanwhile: that is told once when it goes, or when it can be typed in again.
 *
 * Returns what begins one departure. That returns what ends it, with whether the person may leave: a page that is still
 * there `staysMs` later is unlocked, as the editor does it.
 */
export function useTypingWhileLeaving(on: boolean, host: string, staysMs: number): () => (leaves: boolean) => void {
  const now = useRef<LostTyping & { person: number; unwatch: () => void; stays?: ReturnType<typeof setTimeout> } | null>(null)
  const end = useCallback((gone: boolean) => {
    const last = now.current
    now.current = null
    if (!last) return
    last.unwatch(); clearTimeout(last.stays)
    // After the keys pressed until now.
    setTimeout(() => { if (last.person === person && (last.lost || gone && last.lostInside)) tell() })
  }, [])
  useEffect(() => () => end(true), [end])
  return useCallback(() => {
    if (!on) return () => {}
    end(false)
    const own: NonNullable<typeof now.current> = { lost: false, lostInside: false, person, unwatch: () => {} }
    own.unwatch = watchTyping(own, { current: document.activeElement }, host)
    now.current = own
    return leaves => {
      if (now.current !== own) return
      if (leaves) own.stays = setTimeout(() => end(false), staysMs)
      else end(false)
    }
  }, [on, host, staysMs, end])
}
