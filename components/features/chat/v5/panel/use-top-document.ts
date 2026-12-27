"use client"

import { useCallback, useRef, useState } from "react"
import { useDrawerStore } from "@/stores/drawer-store"
import type { V5AttachmentTarget } from "./attachment-preview"

/** How long what was opened waits for a document that never said it began to close. One that did is waited for. */
const NEXT_MS = 60_000

type Wanted = { scope: string; target: V5AttachmentTarget; opener: Element | null }
/** What opens once the document on top is closed: another file here, or `then`, which opens something else (a Sheet, a link). */
type Next = { scope: string; at: number } & ({ target: V5AttachmentTarget; opener: Element | null; then?: undefined } | { then: () => void })
/** `opening`: which opening this is. A document opened again after it closed gets a fresh editor. */
type Entry = Wanted & { opening: number }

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
  /** The opening that is saving to close. What is opened meanwhile, the same document too, opens once it is closed. */
  const closing = useRef<number | null>(null)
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
    if (top && closing.current === top.opening && top.scope === scope) {
      if (restored) return
      next.current = { scope, target: wanted, opener, at: Date.now() }
      setOpensNext(true)
      return
    }
    if (pageOf(target) && pageOf(target) === pageOf(wanted)) {
      next.current = null
      return
    }
    if (editorOf(target) && editorOf(target) !== editorOf(wanted)) {
      next.current = { scope, target: wanted, opener, at: Date.now() }
      setOpensNext(true)
      asking.current = true
      try { closePanelDocument() } finally { asking.current = false }
      return
    }
    next.current = null
    // The same file again keeps its one editor.
    const opening = ++openings.current
    setTop({ scope, target: wanted, opener, opening: top?.scope === scope && editorOf(top.target) && editorOf(top.target) === editorOf(wanted) ? top.opening : opening })
  }, [scope, target, top, pageOf])

  /**
   * `then` takes the place of the document on top once that is closed, which `close` asks for unless it is closing
   * already. Something that opens by itself never takes the place of what a person opened.
   */
  const replace = useCallback((then: () => void, close: () => void, byPerson = true) => {
    if (!current() || !top) return
    if (!byPerson && next.current?.scope === scope) return
    next.current = { scope, then, at: Date.now() }
    setOpensNext(true)
    if (closing.current !== top.opening) close()
  }, [scope, top, current])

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
    const opens = waiting && (top !== null && closing.current === top.opening || Date.now() - waiting.at < NEXT_MS) ? waiting : null
    if (waiting) next.current = null
    closing.current = null
    setOpensNext(false)
    if (opens?.then && !elsewhere) {
      opens.then()
      setTop(now => now === top ? null : now)
      return "replaced"
    }
    const after = opens && !opens.then ? { scope, target: opens.target, opener: opens.opener, opening: ++openings.current } : null
    setTop(now => now === top ? after : now)
    return elsewhere ? "elsewhere" : "closed"
  }, [scope, top, current])

  /** The person chose to stay in the document on top: the file waiting for it no longer opens when it closes later. */
  const stayed = useCallback(() => { if (current()) { next.current = null; setOpensNext(false) } }, [current])
  const clear = useCallback(() => { next.current = null; closing.current = null; setOpensNext(false); setTop(null) }, [])
  /** The document on top began to close, or stays after all. */
  const leaving = useCallback((leaves: boolean) => {
    if (!current() || !top) return
    closing.current = leaves ? top.opening : null
    if (!leaves) { next.current = null; setOpensNext(false) }
  }, [current, top])
  const cancelNext = useCallback(() => { if (asking.current) return; next.current = null; setOpensNext(false) }, [])
  return { target, opener, opening: top && top.scope === scope ? top.opening : 0, opensNext: opensNext && Boolean(target), leaving, cancelNext, replace, show, closed, stayed, clear, current, bind, pageOf }
}
