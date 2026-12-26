"use client"

import { useCallback, useRef, useState } from "react"
import { useDrawerStore } from "@/stores/drawer-store"
import type { V5AttachmentTarget } from "./attachment-preview"

/** How long a file waits for the open document to save and close. */
const NEXT_MS = 60_000

type Entry = { scope: string; target: V5AttachmentTarget; opener: Element | null }

/** What an editor on top holds: a chat file's document or a page. Undefined for a plain preview. */
const editorOf = (target: V5AttachmentTarget | null) => target?.craft?.id ?? target?.page?.id

/** Whether the document or Sheet in the panel has changes that are not saved yet. */
export const panelHasUnsavedWork = () => Boolean(window.document.querySelector('[data-v5-document-host] [data-dirty="true"], [data-testid="sheet-panel-state"][data-dirty="true"]'))

/**
 * Whether the document on top itself may hold changes that are not saved yet: also while it can be typed in, as the
 * last key may not be reported. A Sheet it covers stays mounted anyway.
 */
export const topDocumentUnsaved = () => Boolean(window.document.querySelector('[data-v5-document-host] [data-testid="chat-attachment-craft"]:is([data-dirty="true"], [data-editing="true"])'))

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
export function useTopDocument(scope: string) {
  const [top, setTop] = useState<Entry | null>(null)
  const next = useRef<Entry & { at: number } | null>(null)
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
    }
    if (pageOf(target) && pageOf(target) === pageOf(wanted)) {
      next.current = null
      return
    }
    if (editorOf(target) && editorOf(target) !== editorOf(wanted)) {
      next.current = { scope, target: wanted, opener, at: Date.now() }
      closePanelDocument()
      return
    }
    next.current = null
    setTop({ scope, target: wanted, opener })
  }, [scope, target, pageOf])

  /**
   * The document closed by itself: the file waiting for it opens, unless the person has moved on. It closes only the
   * opening it was made for, which may end late. `elsewhere`: the person is in another chat by then, whose document
   * is left alone. `superseded`: back in this chat, or with another document here, there is nothing left to close.
   */
  const closed = useCallback((): "closed" | "elsewhere" | "superseded" => {
    const elsewhere = visit.current.scope !== scope
    if (!elsewhere && !current()) return "superseded"
    const waiting = next.current?.scope === scope ? next.current : null
    if (waiting) next.current = null
    const after = waiting && Date.now() - waiting.at < NEXT_MS ? { scope, target: waiting.target, opener: waiting.opener } : null
    setTop(now => now === top ? after : now)
    return elsewhere ? "elsewhere" : "closed"
  }, [scope, top, current])

  /** The person chose to stay in the document on top: the file waiting for it no longer opens when it closes later. */
  const stayed = useCallback(() => { if (current()) next.current = null }, [current])
  const clear = useCallback(() => { next.current = null; setTop(null) }, [])
  return { target, opener, show, closed, stayed, clear, current, bind, pageOf }
}
