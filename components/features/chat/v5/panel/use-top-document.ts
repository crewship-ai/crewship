"use client"

import { useCallback, useRef, useState } from "react"
import { useDrawerStore } from "@/stores/drawer-store"
import type { V5AttachmentTarget } from "./attachment-preview"

/** How long what was opened waits for a document that never said it began to close. One that did is waited for. */
const NEXT_MS = 60_000

type Wanted = { scope: string; target: V5AttachmentTarget; opener: Element | null }
/** What opens once the document on top is closed: another file here, or `then`, which opens something else (a Sheet, a link). */
type Next = { scope: string; at: number; /** It is the Sheet under the document, which the person keeps. */ toSheet?: boolean } & ({ target: V5AttachmentTarget; opener: Element | null; then?: undefined } | { then: () => void })
/** `opening`: which opening this is. A document opened again after it closed gets a fresh editor. */
type Entry = Wanted & { opening: number }
/**
 * One closing of the document on top. Its save, its wait and its question belong together and end together: here, by
 * `endLeaving`, and nowhere else. `own`: the person closed it, which goes on whatever becomes of what waits. Otherwise
 * it closes only to make room, and stays once that is taken back.
 */
type Leaving = { opening: number; visit: object; own: boolean; toSheet: boolean; taken: AbortController }

/** What an editor on top holds: a chat file's document or a page. Undefined for a plain preview. */
const editorOf = (target: V5AttachmentTarget | null) => target?.craft?.id ?? target?.page?.id

// What is drawn as `data-holds-work` is `mayHoldWork`, the one rule for whether an editor is asked before it goes:
// unsaved changes, and every moment it can be typed in, from its unlocking on, as the last key may not be reported.

/** Whether the document or Sheet in the panel may hold changes that are not saved yet. */
export const panelHasUnsavedWork = () => Boolean(window.document.querySelector('[data-v5-document-host] [data-holds-work="true"], [data-testid="sheet-panel-state"][data-holds-work="true"]'))

/** Whether the document on top itself may hold changes that are not saved yet. A Sheet it covers stays mounted anyway. */
export const topDocumentUnsaved = () => Boolean(window.document.querySelector('[data-v5-document-host] [data-testid="chat-attachment-craft"][data-holds-work="true"]'))

/** Closes the panel's document through the viewer's own Close, so its unsaved-changes check runs. */
export function closePanelDocument() {
  window.document.querySelector<HTMLElement>('[data-v5-document-host] :is([aria-label="Close Sheet"], [aria-label="Back to artifacts"], [aria-label="Back to chat"], [aria-label="Back to files"], [aria-label^="Close"])')?.click()
}

/**
 * The file of a message shown on top of the chat's right panel. Opening another one never asks the person to close
 * the first: it comes back in sight, finishes its save and closes, and the next file opens in its place. A document
 * that cannot close (unsaved work) stays with its own reason, even when the panel had been closed over it.
 * `scope` names the person, workspace, agent and chat: what one of them had on top is never shown to another.
 */
export function useTopDocument(scope: string, /** A person opened a file here: whatever else waits to open gives way to it. */ onAsked?: () => void) {
  const [top, setTop] = useState<Entry | null>(null)
  // One place for all that waits: the last thing opened wins, whatever it is.
  const next = useRef<Next | null>(null)
  // While the viewer's Close is pressed from here, which is no person taking back what they opened.
  const asking = useRef(false)
  const asked = useRef(onAsked)
  asked.current = onAsked
  const openings = useRef(0)
  /** Under way while the document on top saves to close. What is opened meanwhile, the same document too, opens once it is closed. */
  const closing = useRef<Leaving | null>(null)
  const [opensNext, setOpensNext] = useState(false)
  const target = top && top.scope === scope ? top.target : null
  const opener = top && top.scope === scope ? top.opener : null
  // One stay in one chat. An editor may finish its save after the person left, or left and came back.
  const visit = useRef({ scope })
  if (visit.current.scope !== scope) visit.current = { scope }
  const here = visit.current
  const latest = useRef(top)
  latest.current = top
  /** Whether this very opening is still on top, in the same stay. For what runs after a save. */
  const current = useCallback(() => visit.current === here && latest.current === top, [here, top])
  /** The closing of this very opening in this stay. */
  const mine = useCallback(() => closing.current && top && closing.current.opening === top.opening && closing.current.visit === here ? closing.current : null, [top, here])
  const wait = useCallback((wanted: Next) => {
    next.current = wanted
    setOpensNext(true)
    const now = mine()
    if (now) now.toSheet = Boolean(wanted.toSheet)
  }, [mine])
  /** What waits here is off. The document goes on closing if it does. */
  const dropNext = useCallback(() => {
    if (next.current && next.current.scope !== scope) return
    next.current = null
    setOpensNext(false)
  }, [scope])
  /** Ends this closing with all that belongs to it. `takenBack`: before it was done, so its save and its question are called off. */
  const endLeaving = useCallback((takenBack = false) => {
    const now = mine()
    dropNext()
    if (!now) return
    closing.current = null
    if (takenBack) now.taken.abort()
  }, [mine, dropNext])
  // For what is about the document on top whichever it is. Its callers are effects: these never change.
  const onTop = useRef({ mine, dropNext, endLeaving })
  onTop.current = { mine, dropNext, endLeaving }

  // The attachment ID and the page returned by the document endpoint address one editor.
  const resolved = useRef(new Map<string, string>())
  const bind = useCallback((attachment: string, pageId: string) => {
    resolved.current.set(JSON.stringify([scope, attachment]), pageId)
  }, [scope])
  const pageOf = useCallback((item: V5AttachmentTarget | null) => item?.page?.id ??
    (item?.craft ? resolved.current.get(JSON.stringify([scope, item.craft.id])) : undefined), [scope])
  /** `restored`: opened again on return to the chat, so the panel stays as open or closed as it is. */
  const show = useCallback((wanted: V5AttachmentTarget, opener: Element | null = null, restored = false) => {
    if (!restored) {
      const drawer = useDrawerStore.getState()
      if (drawer.activeTab !== "files") drawer.setActiveTab("artifacts")
      drawer.setOpen(true)
      asked.current?.()
    }
    if (mine()) {
      if (!restored) wait({ scope, target: wanted, opener, at: Date.now() })
      return
    }
    if (pageOf(target) && pageOf(target) === pageOf(wanted)) {
      dropNext()
      return
    }
    if (editorOf(target) && editorOf(target) !== editorOf(wanted)) {
      wait({ scope, target: wanted, opener, at: Date.now() })
      asking.current = true
      try { closePanelDocument() } finally { asking.current = false }
      return
    }
    dropNext()
    // The same file again keeps its one editor.
    const opening = ++openings.current
    setTop({ scope, target: wanted, opener, opening: top?.scope === scope && editorOf(top.target) && editorOf(top.target) === editorOf(wanted) ? top.opening : opening })
  }, [scope, target, top, pageOf, mine, wait, dropNext])

  /**
   * `then` takes the place of the document on top once that is closed, which `close` asks for unless it is closing
   * already. Something that opens by itself never takes the place of what a person opened.
   */
  const replace = useCallback((then: () => void, close: () => void, byPerson = true, toSheet = false) => {
    if (!current() || !top) return
    if (!byPerson && next.current?.scope === scope) return
    wait({ scope, then, at: Date.now(), toSheet })
    if (!mine()) close()
  }, [scope, top, current, mine, wait])

  /**
   * The document closed by itself: the file waiting for it opens, unless the person has moved on. It closes only the
   * opening it was made for, which may end late. `elsewhere`: the person is in another chat by then, whose document
   * is left alone. `superseded`: back in this chat, or with another document here, there is nothing left to close.
   * `replaced`: something else than a file took its place.
   */
  const closed = useCallback((): "closed" | "elsewhere" | "superseded" | "replaced" => {
    const elsewhere = visit.current.scope !== scope
    if (!elsewhere && !current()) return "superseded"
    const waiting = next.current?.scope === scope ? next.current : null
    const opens = waiting && (mine() || Date.now() - waiting.at < NEXT_MS) ? waiting : null
    endLeaving()
    if (opens?.then && !elsewhere) {
      opens.then()
      setTop(now => now === top ? null : now)
      return "replaced"
    }
    const after = opens && !opens.then ? { scope, target: opens.target, opener: opens.opener, opening: ++openings.current } : null
    setTop(now => now === top ? after : now)
    return elsewhere ? "elsewhere" : "closed"
  }, [scope, top, current, mine, endLeaving])

  /** What waited is taken back: a document that closes only to make room for it stays. One the person closed goes on closing. */
  const takeBack = useCallback(() => { if (onTop.current.mine()?.own) onTop.current.dropNext(); else onTop.current.endLeaving(true) }, [])
  /** The person chose to stay in the document on top: the file waiting for it no longer opens when it closes later. */
  const stayed = useCallback(() => { if (current()) takeBack() }, [current, takeBack])
  /** The document on top goes at once. A question about it goes with it. */
  const clear = useCallback(() => { onTop.current.endLeaving(); setTop(null) }, [])
  /**
   * The document on top began to close, or stays after all. Asked again while it closes, what it closes for is as it was.
   * The signal: this closing was taken back before it was done.
   */
  const leaving = useCallback((leaves: boolean): AbortSignal | undefined => {
    // An answer that comes late ends only its own closing, not what was begun here since.
    if (!leaves) { if (mine() || current()) endLeaving(); return }
    if (!current() || !top) return
    const waits = next.current?.scope === scope ? next.current : null
    closing.current = mine() ?? { opening: top.opening, visit: here, own: !waits, toSheet: Boolean(waits?.toSheet), taken: new AbortController() }
    return closing.current.taken.signal
  }, [current, top, scope, here, mine, endLeaving])
  /**
   * What waits no longer opens. `late`: nobody took it back, it only waited too long, so what the document closes for
   * is as it was. Otherwise the person pressed its own Close meanwhile, and it closes for that.
   */
  const cancelNext = useCallback((late = false) => {
    if (asking.current) return
    onTop.current.dropNext()
    const now = onTop.current.mine()
    if (now && !late) now.own = true
  }, [])
  /** Whether the document on top closes for the Sheet under it to be seen. */
  const toSheet = useCallback(() => Boolean(onTop.current.mine()?.toSheet), [])
  const giveUpNext = useCallback(() => onTop.current.dropNext(), [])
  return { /** The person closed the panel. */ panelClosed: takeBack, toSheet, /** What waits is off, for something else that waits instead. */ dropNext: giveUpNext, target, opener, opening: top && top.scope === scope ? top.opening : 0, opensNext: opensNext && Boolean(target), leaving, cancelNext, replace, show, closed, stayed, clear, current, bind, pageOf }
}
