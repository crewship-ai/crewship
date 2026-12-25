"use client"

import { useCallback, useRef, useState } from "react"
import { useDrawerStore } from "@/stores/drawer-store"
import type { V5AttachmentTarget } from "./attachment-preview"

/** How long a file waits for the open document to save and close. */
const NEXT_MS = 60_000

type Session = string | null | undefined

/** What an editor on top holds: a chat file's document or a page. Undefined for a plain preview. */
const editorOf = (target: V5AttachmentTarget | null) => target?.craft?.id ?? target?.page?.id

/** Whether the document or Sheet in the panel has changes that are not saved yet. */
export const panelHasUnsavedWork = () => Boolean(window.document.querySelector('[data-v5-document-host] [data-dirty="true"], [data-testid="sheet-panel-state"][data-dirty="true"]'))

/** Closes the panel's document through the viewer's own Close, so its unsaved-changes check runs. */
export function closePanelDocument() {
  window.document.querySelector<HTMLElement>('[data-v5-document-host] :is([aria-label="Close Sheet"], [aria-label="Back to artifacts"], [aria-label="Back to chat"], [aria-label="Back to files"], [aria-label^="Close"])')?.click()
}

/**
 * The file of a message shown on top of the chat's right panel. Opening another one never asks the person to close
 * the first: it comes back in sight, finishes its save and closes, and the next file opens in its place. A document
 * that cannot close (unsaved work) stays with its own reason, even when the panel had been closed over it.
 */
export function useTopDocument(sessionId: Session) {
  const [top, setTop] = useState<{ sessionId: Session; target: V5AttachmentTarget } | null>(null)
  const next = useRef<{ sessionId: Session; target: V5AttachmentTarget; at: number } | null>(null)
  const target = top && top.sessionId === sessionId ? top.target : null

  // The attachment ID and the page returned by the document endpoint address one editor.
  const resolved = useRef(new Map<string, string>())
  const bind = useCallback((attachment: string, pageId: string) => {
    resolved.current.set(JSON.stringify([sessionId, attachment]), pageId)
  }, [sessionId])
  const show = useCallback((wanted: V5AttachmentTarget) => {
    const drawer = useDrawerStore.getState()
    if (drawer.activeTab !== "files") drawer.setActiveTab("artifacts")
    drawer.setOpen(true)
    const pageOf = (item: V5AttachmentTarget | null) => item?.page?.id ??
      (item?.craft ? resolved.current.get(JSON.stringify([sessionId, item.craft.id])) : undefined)
    if (pageOf(target) && pageOf(target) === pageOf(wanted)) {
      next.current = null
      return
    }
    if (editorOf(target) && editorOf(target) !== editorOf(wanted)) {
      next.current = { sessionId, target: wanted, at: Date.now() }
      closePanelDocument()
      return
    }
    next.current = null
    setTop({ sessionId, target: wanted })
  }, [sessionId, target])

  /** The document closed by itself: the file waiting for it opens, unless the person has moved on. */
  const closed = useCallback(() => {
    const waiting = next.current
    next.current = null
    setTop(waiting && waiting.sessionId === sessionId && Date.now() - waiting.at < NEXT_MS ? { sessionId, target: waiting.target } : null)
  }, [sessionId])

  const clear = useCallback(() => { next.current = null; setTop(null) }, [])
  return { target, show, closed, clear, bind }
}
