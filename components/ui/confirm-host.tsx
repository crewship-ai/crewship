"use client"

import * as React from "react"

import { ConfirmDialog, type Consequence } from "@/components/ui/confirm-dialog"

/**
 * One in-page confirmation for code that cannot render a dialog of its own:
 * a navigation guard, or a hook shared with another team's editor. The shell
 * mounts a single <ConfirmHost /> (components/providers.tsx); `askConfirm`
 * puts the question there and answers a promise.
 *
 * Callers check `confirmHostMounted()` first and keep their own path when it
 * is false — a standalone component root or a unit test has no shell.
 */
export interface ConfirmRequest {
  title: string
  description?: React.ReactNode
  consequences?: Consequence[]
  confirmLabel: string
  cancelLabel?: string
  destructive?: boolean
  /**
   * A newer question with the same key takes the place of the older one, which
   * is answered "no". Only for callers whose "no" changes nothing: a person who
   * presses Back twice is asked once, about the last press. It names what the
   * question is about: one about another editor must not be replaced.
   */
  replaceKey?: string
  /** Withdraws the question (answered "no") when what it is about is gone. */
  signal?: AbortSignal
}

type Pending = ConfirmRequest & { answer: (ok: boolean) => void }

/** Between two questions, so that a double click does not answer the next one. */
export const NEXT_QUESTION_MS = 300

let hosts = 0
let waiting: Pending[] = []
let current: Pending | null = null
let answeredAt = -Infinity
let timer: ReturnType<typeof setTimeout> | undefined
const listeners = new Set<() => void>()

function emit() {
  for (const l of listeners) l()
}

export function confirmHostMounted(): boolean {
  return hosts > 0
}

/**
 * Shows the question in the mounted host. Questions are asked one at a time, in
 * order: a "no" nobody said would drop a save or leave a file as it was.
 */
export function askConfirm(request: ConfirmRequest): Promise<boolean> {
  return new Promise((resolve) => {
    if (request.signal?.aborted) return resolve(false)
    const withdraw = () => settle(asked, false)
    const asked: Pending = { ...request, answer: (ok) => { request.signal?.removeEventListener("abort", withdraw); resolve(ok) } }
    request.signal?.addEventListener("abort", withdraw, { once: true })
    const at = request.replaceKey === undefined ? -1 : waiting.findIndex((p) => p.replaceKey === request.replaceKey)
    if (at < 0) waiting = [...waiting, asked]
    else {
      const older = waiting[at]
      waiting = waiting.map((p) => p === older ? asked : p)
      if (current === older) current = asked
      older.answer(false)
    }
    showNext()
    if (hosts === 0) queueMicrotask(dropIfNobody)
  })
}

function showNext() {
  clearTimeout(timer)
  const wait = answeredAt + NEXT_QUESTION_MS - performance.now()
  if (!current && waiting.length) {
    if (wait > 0) timer = setTimeout(showNext, wait)
    else current = waiting[0]
  }
  emit()
}

/** Answers this question only; one that is already answered stays so. */
function settle(p: Pending, ok: boolean) {
  if (!waiting.includes(p)) return
  waiting = waiting.filter((other) => other !== p)
  if (current === p) {
    current = null
    answeredAt = performance.now()
  }
  showNext()
  p.answer(ok)
}

/**
 * Nobody can answer any more: every question is answered "no", so that no
 * caller waits forever and no old question shows up in a later host.
 */
function dropAll() {
  clearTimeout(timer)
  const left = waiting
  waiting = []
  current = null
  emit()
  for (const p of left) p.answer(false)
}

const dropIfNobody = () => { if (hosts === 0) dropAll() }

/** Who gives the keyboard to something else after a question, and what had it before. It holds until the next question:
 * this one may still be fading out when the waiting ends. */
let claim: { from?: HTMLElement; waiting: boolean } | null = null
/** The element the last question gave the keyboard back to. */
let returned: HTMLElement | null = null

/**
 * The keyboard goes elsewhere after the question that was just answered, but maybe not at once: it is
 * not given back to what had it before, such as the link that led to the question, where Enter would ask again.
 * `release(true)` gives it back when nothing else has it.
 */
export function claimKeyboard(): (giveBack?: boolean) => void {
  const own: { from?: HTMLElement; waiting: boolean } = { waiting: true }
  claim = own
  // The question may have gone already.
  if (returned && document.activeElement === returned) { own.from = returned; returned.blur() }
  returned = null
  return (giveBack = false) => {
    own.waiting = false
    if (giveBack && own.from?.isConnected && nobodyHasKeyboard()) own.from.focus({ preventScroll: true })
  }
}

/** Something waits to take the keyboard: the page does not rest it on a heading of its own meanwhile. */
export const keyboardAwaited = () => claim?.waiting === true

const nobodyHasKeyboard = () => !document.activeElement || document.activeElement === document.body

export function ConfirmHost() {
  const pending = React.useSyncExternalStore(
    (l) => {
      listeners.add(l)
      return () => listeners.delete(l)
    },
    () => current,
    () => null,
  )
  React.useLayoutEffect(() => {
    hosts += 1
    return () => {
      hosts -= 1
      // Not at once: StrictMode, or a shell drawn anew, mounts it again right away.
      queueMicrotask(dropIfNobody)
    }
  }, [])
  // No trigger opened this dialog, so nothing would get the keyboard back: a person who chose to keep editing
  // goes on where they were. Whatever took the focus meanwhile keeps it.
  const open = pending != null
  const before = React.useRef<Element | null>(null)
  React.useLayoutEffect(() => { if (open) { before.current = document.activeElement; claim = null; returned = null } }, [open])
  const returnFocus = React.useCallback(() => {
    const from = before.current
    before.current = null
    if (!(from instanceof HTMLElement) || !from.isConnected || !nobodyHasKeyboard()) return
    if (claim) { claim.from = from; return }
    returned = from
    from.focus({ preventScroll: true })
  }, [])
  return (
    <ConfirmDialog
      open={open}
      onCloseAutoFocus={returnFocus}
      onOpenChange={(open) => {
        // The dialog also reports its close after a confirm: by then another
        // question may be up, and this is not its answer.
        if (!open && pending) settle(pending, false)
      }}
      title={pending?.title ?? ""}
      description={pending?.description}
      consequences={pending?.consequences}
      confirmLabel={pending?.confirmLabel ?? "OK"}
      cancelLabel={pending?.cancelLabel}
      destructive={pending?.destructive}
      onConfirm={() => { if (pending) settle(pending, true) }}
    />
  )
}
