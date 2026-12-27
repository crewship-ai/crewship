"use client"

import { Conversation, ConversationContent } from "@/components/ai-elements/conversation"
import type { ChatTurn } from "@/hooks/use-chat"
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
      <ConversationContent className={`${V5_COLUMN} gap-6 py-6`} scrollClassName={V5_SCROLLER_FOCUS}>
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
