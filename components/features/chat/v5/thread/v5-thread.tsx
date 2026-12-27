"use client"

import { useEffect, useRef } from "react"
import { useStickToBottomContext } from "use-stick-to-bottom"
import { Conversation, ConversationContent } from "@/components/ai-elements/conversation"
import type { ChatTurn } from "@/hooks/use-chat"
import { MESSAGE_ANCHOR_EVENT } from "@/hooks/use-message-anchor"
import { MessageAnchorRelease } from "../../message-anchor-release"
import { PinToTopSpacer } from "../../pin-to-top-spacer"
import { V5StickJump } from "./v5-jump-to-latest"
import { V5Working, type WorkingClock } from "./v5-working"
import { THREAD_SESSION_ATTR, useThreadWindow, V5EarlierTurns } from "./v5-thread-window"
import { V5ThreadSkeleton } from "./v5-thread-skeleton"

/** The reading column every v5 row sits in; the composer shares its centre and width. */
export const V5_COLUMN = "mx-auto w-full max-w-[var(--thread-max-width)] px-[var(--thread-inset)]"
/**
 * The thread scroller takes keyboard focus (browsers make a scroll box without
 * focusable content a tab stop, so arrows and Page Down scroll it). Its ring is
 * inset: the scroller fills the pane, and an outer ring would be clipped.
 */
export const V5_SCROLLER_FOCUS = "focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring"

/**
 * Whether the run is working but has no assistant row to carry the mark yet
 * (the message went out, nothing has come back). The assistant turn draws its
 * own mark once it exists.
 */
export function needsPendingMark(turns: ChatTurn[], isStreaming: boolean): boolean {
  if (!isStreaming) return false
  const last = turns[turns.length - 1]
  return !last || last.role !== "assistant" || !last.isStreaming
}

/** The end counts as reached this close to it: the library itself stops a pixel short. */
const AT_END_PX = 4
/** A scroll this soon after the reader's wheel, finger or key, or after such a scroll, is still theirs. */
const READER_MS = 500

/**
 * StickToBottom follows growing content, not a shrinking window: a phone's keyboard or a notice took the last reply
 * out of sight. Somebody at the end stays there; a reader further up keeps their place, and so does a message pinned
 * to the top while its reply is being written.
 *
 * A thread is at its end until the reader leaves it or a jump to a message does. With a new size the browser moves the
 * view up too, but only as far as TO the end, and the library only moves it down. So a view further up than the browser
 * can put it is the reader's, also without a wheel, finger or key: find in page, a screen reader, a script. Known limit:
 * when the thread's height changes at the same moment, a smaller move without such input can be taken for the browser's,
 * and the view goes back to the end. The library's own flags do not tell: a tap in the message box takes the tab bar
 * away, the taller thread is moved up to fit, and the library reads that as the reader.
 *
 * It then stops following too, also when a notice kept the thread at its end and went again. So when the library let
 * go and nobody left, it is told to go on. The other way round, it ignores a scroll that comes with new content:
 * somebody who left then is let go, or the next line would take them back.
 */
function StayAtEndWhenShorter({ isStreaming, sessionId }: { isStreaming: boolean; sessionId: string }) {
  const { scrollRef, contentRef, state, stopScroll, scrollToBottom } = useStickToBottomContext()
  const streaming = useRef(isStreaming)
  streaming.current = isStreaming
  useEffect(() => {
    const scroller = scrollRef.current
    if (!scroller || typeof ResizeObserver === "undefined") return
    const isEnd = () => scroller.scrollHeight - scroller.clientHeight - scroller.scrollTop <= AT_END_PX
    const spacer = () => scroller.querySelector<HTMLElement>("[data-pin-spacer]")
    const pinned = () => (spacer()?.offsetHeight ?? 0) > 0
    // The empty room under a short reply is not its end.
    const hidden = () => spacer()!.getBoundingClientRect().top - scroller.getBoundingClientRect().top - scroller.clientHeight
    const measure = () => ({ top: scroller.scrollTop, height: scroller.clientHeight, full: scroller.scrollHeight, room: window.innerHeight, end: !pinned() || hidden() <= AT_END_PX })
    let seen = measure()

    let away = false
    let input = -Infinity
    let held = false
    let decided = 0
    const byReader = () => held || performance.now() - input < READER_MS
    const leave = () => {
      if (!away) stopScroll()
      away = true
    }
    const follow = () => { if (!away && !state.isAtBottom && !byReader()) void scrollToBottom() }
    const look = () => {
      const moved = scroller.scrollTop - seen.top
      const resized = scroller.clientHeight !== seen.height || scroller.scrollHeight !== seen.full
      // The highest place a new size alone can put the view: the end of the shortest content in the tallest thread. The
      // tab bar can go and the keyboard come before anybody hears of it, and the thread was taller in between: when its
      // height changed, only the window limits how tall.
      const tallest = scroller.clientHeight === seen.height ? seen.height : Math.max(seen.room, seen.height, scroller.clientHeight)
      const fit = Math.min(seen.top - Math.max(0, seen.full - scroller.scrollHeight), Math.min(seen.full, scroller.scrollHeight) - tallest)
      if (moved > 0 && isEnd()) away = false
      // Between the two, content may have grown after the browser's move: there only the reader's input tells.
      else if (moved < 0 && !isEnd() && (!resized || scroller.scrollTop < fit - AT_END_PX || byReader())) leave()
    }
    const onScroll = () => {
      look()
      // A thread goes on moving after the finger left it.
      if (byReader()) input = performance.now()
      // A new height is for the observer below, which has to know what was in view before it.
      if (scroller.clientHeight === seen.height) seen = measure()
      // The library decides a millisecond after the scroll.
      window.clearTimeout(decided)
      decided = window.setTimeout(follow, 2)
    }
    const observer = new ResizeObserver(() => {
      look()
      if (scroller.clientHeight < seen.height && !away && seen.end) {
        if (!pinned()) scroller.scrollTop = scroller.scrollHeight
        else if (!streaming.current && hidden() > 0) scroller.scrollTop += hidden()
      }
      seen = measure()
      follow()
    })
    observer.observe(scroller)
    // The padding under the last reply changes with the keyboard too.
    if (contentRef.current) observer.observe(contentRef.current, { box: "border-box" })

    const onInput = () => { input = performance.now() }
    const onWheel = (event: WheelEvent) => {
      if (event.deltaY >= 0) return
      onInput()
      // Also when there is nothing left above to scroll to.
      if (!isEnd()) leave()
    }
    const onKey = (event: KeyboardEvent) => { if (["ArrowUp", "PageUp", "Home", " "].includes(event.key)) onInput() }
    // The scrollbar, or a selection dragged past the edge.
    const onDown = (event: PointerEvent) => { held = event.pointerType === "mouse" }
    const onUp = () => { if (held) { held = false; onInput() } }
    const onJump = (event: Event) => { if ((event as CustomEvent<{ sessionId?: string }>).detail?.sessionId === sessionId) away = true }
    const stop = new AbortController()
    const on = { passive: true, signal: stop.signal }
    scroller.addEventListener("scroll", onScroll, on)
    scroller.addEventListener("wheel", onWheel, on)
    scroller.addEventListener("touchmove", onInput, on)
    scroller.addEventListener("keydown", onKey, on)
    scroller.addEventListener("pointerdown", onDown, on)
    window.addEventListener("pointerup", onUp, on)
    window.addEventListener("pointercancel", onUp, on)
    window.addEventListener(MESSAGE_ANCHOR_EVENT, onJump, on)
    return () => { observer.disconnect(); window.clearTimeout(decided); stop.abort() }
  }, [scrollRef, contentRef, state, stopScroll, scrollToBottom, sessionId])
  return null
}

export interface V5ThreadProps {
  sessionId: string
  turns: ChatTurn[]
  /** Keys per turn (ChatPanel's stable keys). */
  turnKeys: string[]
  renderTurn: (turn: ChatTurn, index: number) => React.ReactNode
  isStreaming: boolean
  stopping?: boolean
  /** Shown when the thread has no turns and history is not loading. */
  empty?: React.ReactNode
  /** Above the first turn: the incomplete-record note, a history error. */
  header?: React.ReactNode
  /** Under the last turn: entity status, document results, a model-retry line. */
  footer?: React.ReactNode
  pinNonce: number
  pinTurnId: string | null
  historyLoading?: boolean
  /** When the thread saw the current run start (the working line's clock). */
  workingSince?: WorkingClock
  /** The pending working line's words ("Working on it…" unless the run is a Remember from this chat). */
  workingLabel?: string
}

/**
 * The v5 reading column (PRD V1, V12) on use-stick-to-bottom: it follows new
 * output only while the reader is at the bottom, so scrolling up during a
 * stream keeps their place, and the round button brings them back with the
 * number of messages they missed. A long thread draws only its newest turns
 * (v5-thread-window), with earlier ones a click away.
 */
export function V5Thread({ sessionId, turns, turnKeys, renderTurn, isStreaming, stopping = false, empty, header, footer, pinNonce, pinTurnId, historyLoading = false, workingSince, workingLabel = "Working on it…" }: V5ThreadProps) {
  const { start, showFrom } = useThreadWindow(sessionId, turns)
  return (
    <Conversation data-testid="v5-thread" {...{ [THREAD_SESSION_ATTR]: sessionId }}>
      <MessageAnchorRelease sessionId={sessionId} sendNonce={pinNonce} />
      <StayAtEndWhenShorter isStreaming={isStreaming} sessionId={sessionId} />
      {/* A short window or a phone's keyboard leaves the thread a few lines: the room under the last reply must not push it out. The list does the same. */}
      <ConversationContent className={`${V5_COLUMN} gap-6 py-6 [@media(max-height:640px)]:pb-2 max-md:in-data-typing:pb-2`} scrollClassName={V5_SCROLLER_FOCUS}>
        {header}
        {turns.length === 0 && !historyLoading && empty}
        {turns.length === 0 && historyLoading && <V5ThreadSkeleton />}
        <V5EarlierTurns start={start} onShow={showFrom} />
        {turns.slice(start).map((turn, offset) => {
          const idx = start + offset
          return <div key={turnKeys[idx] ?? turn.id} className="min-w-0">{renderTurn(turn, idx)}</div>
        })}
        {needsPendingMark(turns, isStreaming) && <V5Working label={workingLabel} startedAt={turns.findLast((turn) => turn.role === "user")?.timestamp} stopping={stopping} clock={workingSince} />}
        {footer}
        <PinToTopSpacer pinNonce={pinNonce} pinTurnId={pinTurnId} sessionId={sessionId} />
      </ConversationContent>
      <V5StickJump messageCount={turns.length} />
    </Conversation>
  )
}
