"use client"

import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react"
import { useStickToBottomContext } from "use-stick-to-bottom"
import type { ChatTurn } from "@/hooks/use-chat"

/**
 * V12: a long thread draws only its newest turns. A chat opens with the last
 * TAIL turns; "Show earlier messages" adds EARLIER more above, keeping the
 * reader's place. New turns are added under the window, never taken off its
 * top, so nothing moves under someone reading further up while a reply
 * streams. A stream re-renders at most the window, not the whole history.
 */
export const V5_THREAD_TAIL = 80
export const V5_THREAD_EARLIER = 200

const REVEAL_EVENT = "crewship:v5-reveal-turn"
const TURNS_EVENT = "crewship:v5-thread-turns"

/** On a thread's outermost element: whose turns are inside, when more than one chat is on the page. */
export const THREAD_SESSION_ATTR = "data-thread-session"

/** Asks the open thread to draw a turn it holds outside its window (search or a link jumps to an old message). */
export function revealThreadTurn(turnId: string, sessionId?: string): void {
  window.dispatchEvent(new CustomEvent(REVEAL_EVENT, { detail: { turnId, sessionId } }))
}

/** Subscribes the thread of `sessionId` to reveal requests (the virtual list scrolls to the turn); returns the unsubscribe. */
export function onRevealThreadTurn(sessionId: string, handler: (turnId: string) => void): () => void {
  const listener = (event: Event) => {
    const detail = (event as CustomEvent<{ turnId?: string; sessionId?: string }>).detail
    if (detail?.turnId && (!detail.sessionId || detail.sessionId === sessionId)) handler(detail.turnId)
  }
  window.addEventListener(REVEAL_EVENT, listener)
  return () => window.removeEventListener(REVEAL_EVENT, listener)
}

/** The thread says that its turns changed (its history came, a message was added), drawn or not. */
export function useAnnounceTurns(sessionId: string, turns: ChatTurn[]) {
  const first = turns[0]?.id
  const count = turns.length
  useEffect(() => { window.dispatchEvent(new CustomEvent(TURNS_EVENT, { detail: { sessionId } })) }, [sessionId, first, count])
}

export function onThreadTurns(sessionId: string, handler: () => void): () => void {
  const listener = (event: Event) => {
    if ((event as CustomEvent<{ sessionId?: string }>).detail?.sessionId === sessionId) handler()
  }
  window.addEventListener(TURNS_EVENT, listener)
  return () => window.removeEventListener(TURNS_EVENT, listener)
}

/** The first turn index the thread draws, for this session. */
export function useThreadWindow(sessionId: string, turns: ChatTurn[]) {
  // The window is held by the id of its first turn, so it stays put while
  // turns are added under it and a history reload keeps it; another session's
  // or a replaced turn is not found, and the window falls back to the tail.
  const [anchor, setAnchor] = useState<{ sessionId: string; turnId: string } | null>(null)
  const tailStart = Math.max(0, turns.length - V5_THREAD_TAIL)
  const at = anchor && anchor.sessionId === sessionId ? turns.findIndex((turn) => turn.id === anchor.turnId) : -1
  const start = at >= 0 ? Math.min(at, tailStart) : tailStart
  const firstId = turns[start]?.id
  useEffect(() => {
    if (firstId && at < 0) setAnchor({ sessionId, turnId: firstId })
  }, [firstId, at, sessionId])

  const turnsRef = useRef(turns)
  turnsRef.current = turns
  const startRef = useRef(start)
  startRef.current = start
  const showFrom = useCallback((next: number) => {
    const id = turnsRef.current[Math.max(0, next)]?.id
    if (id) setAnchor({ sessionId, turnId: id })
  }, [sessionId])

  useEffect(() => onRevealThreadTurn(sessionId, (id) => {
    const index = turnsRef.current.findIndex((turn) => turn.id === id)
    if (index >= 0 && index < startRef.current) setAnchor({ sessionId, turnId: id })
  }), [sessionId])
  useAnnounceTurns(sessionId, turns)

  return { start, showFrom }
}

/**
 * The button above the window. Drawing earlier turns grows the content above
 * the reader; the scroll position grows by the same height, so the turn they
 * were reading stays where it was.
 */
export function V5EarlierTurns({ start, onShow }: { start: number; onShow: (next: number) => void }) {
  const { scrollRef } = useStickToBottomContext()
  const before = useRef<{ height: number; top: number } | null>(null)
  useLayoutEffect(() => {
    const el = scrollRef.current
    const saved = before.current
    if (!el || !saved) return
    before.current = null
    el.scrollTop = saved.top + (el.scrollHeight - saved.height)
  }, [start, scrollRef])
  if (start <= 0) return null
  const show = () => {
    const el = scrollRef.current
    if (el) before.current = { height: el.scrollHeight, top: el.scrollTop }
    onShow(start - V5_THREAD_EARLIER)
  }
  return (
    <div className="flex justify-center">
      <button
        type="button"
        data-testid="v5-show-earlier"
        onClick={show}
        className="inline-flex min-h-8 items-center rounded-full border border-border px-3 text-label text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]"
      >
        Show earlier messages · {start} more
      </button>
    </div>
  )
}
