"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { Virtuoso, type VirtuosoHandle } from "react-virtuoso"
import { ArrowDownIcon, Bot } from "lucide-react"

import { Button } from "@/components/ui/button"
import { ConversationEmptyState } from "@/components/ai-elements/conversation"
import type { ChatTurn } from "@/hooks/use-chat"
import { MESSAGE_ANCHOR_EVENT } from "@/hooks/use-message-anchor"
import { TurnRenderer } from "./turn-renderer"
import { onRevealThreadTurn, THREAD_SESSION_ATTR, useAnnounceTurns } from "./v5/thread/v5-thread-window"

/** The virtualized chat list switch. The classic path renders every
 *  turn inside StickToBottom + AnimatePresence, which keeps hundreds of
 *  animated nodes mounted on long conversations; the virtual path mounts
 *  only the viewport.
 *
 *  - Chat v5 (PRD V12): on by default. `localStorage["crewship.virtualChat"]
 *    = "0"` turns it off in one browser. The v5 surface keeps its own thread
 *    for the empty page and the first history read, and search reaches
 *    off-screen turns through `revealThreadTurn` (scrollToIndex here).
 *  - Classic chat: off by default; `"1"` turns it on.
 *
 *  Known tradeoffs vs the classic path:
 *  - no pin-to-top spacer (the just-sent question doesn't anchor to the
 *    viewport top while the reply streams; follow-bottom is used instead),
 *  - no popLayout exit animations for removed turns,
 *  - classic path: a history *replace* after mount may land mid-list (v5
 *    mounts the list only once turns are loaded).
 */
export function virtualChatEnabled(defaultOn = false): boolean {
  if (typeof window === "undefined") return false
  try {
    const value = window.localStorage.getItem("crewship.virtualChat")
    if (value === "1") return true
    if (value === "0") return false
  } catch {
    // Storage blocked: the default stands.
  }
  return defaultOn
}

interface VirtualConversationProps {
  canChat?: boolean
  turns: ChatTurn[]
  workspaceId?: string
  renderEntityCards?: (turn: ChatTurn) => React.ReactNode
  sessionId: string
  agentId: string
  agentName?: string
  historyLoading: boolean
  isStreaming: boolean
  animateAfter: number
  onCopy: (s: string) => Promise<boolean>
  onFileClick: (s: string) => void
  onRegenerate?: () => void
  /** The not-run note that offers Send again, and its action. */
  sendAgain?: { turnId: string; label?: string; run: () => void }
  onEditUserMessage?: (turnId: string, newContent: string) => void
  resolveAuthorName: (userId: string) => string | null
  /** Forwarded to TurnRenderer — see the prop's note there. */
  resolveAskProvenance?: (content: string) => string | null
  /** Rendered under the last turn (streaming indicator). */
  footer?: React.ReactNode
  /** Draws a row instead of TurnRenderer (the v5 thread). */
  renderTurn?: (turn: ChatTurn, index: number) => React.ReactNode
  /** Draws the scroll-to-latest control instead of the default round button. */
  renderJump?: (state: { atBottom: boolean; jump: () => void }) => React.ReactNode
  /**
   * Incremented on every locally sent message: resume following the latest output.
   */
  pinNonce?: number
  pinTurnId?: string | null
  /**
   * Keep the list mounted when it has no turns (v5: an empty list here is a
   * history read in flight, never a new chat), so its scroll state survives.
   */
  keepListWhenEmpty?: boolean
  /** The list's test id (the v5 thread keeps "v5-thread" in both list modes). */
  testId?: string
  /** Rendered above the first turn (scrolls with the list). */
  header?: React.ReactNode
  /** Classes for each row's centred column. */
  rowClassName?: string
  /** Extra classes for the scroll box (v5: its keyboard focus ring). */
  scrollerClassName?: string
}

/**
 * Virtualized message list (react-virtuoso). Dynamic row heights are
 * re-measured automatically, so the streaming mutation of the last turn
 * grows its row live; `followOutput` keeps the viewport glued to the bottom
 * only while the user is already there — scrolling up to read history is
 * never hijacked by incoming tokens.
 */
// Stable component map for Virtuoso: an inline `Footer: () => …` closure is
// a NEW component type every render, so React remounted the footer subtree
// per token batch while streaming (StreamingIndicator's fade-in replayed —
// visible flicker). The footer node travels through Virtuoso's `context`
// prop instead; the type stays referentially stable.
type VirtuosoCtx = { footer: React.ReactNode; header?: React.ReactNode }
const VirtuosoFooter = ({ context }: { context?: VirtuosoCtx }) => (
  <div className="mx-auto w-full max-w-3xl px-4">{context?.footer}</div>
)
const VirtuosoHeader = ({ context }: { context?: VirtuosoCtx }) => <>{context?.header}</>
const VIRTUOSO_COMPONENTS = { Footer: VirtuosoFooter, Header: VirtuosoHeader }

export function VirtualConversation({
  canChat = true,
  turns,
  workspaceId,
  renderEntityCards,
  sessionId,
  agentId,
  agentName,
  historyLoading,
  isStreaming,
  animateAfter,
  onCopy,
  onFileClick,
  onRegenerate,
  sendAgain,
  onEditUserMessage,
  resolveAuthorName,
  resolveAskProvenance,
  footer,
  renderTurn,
  renderJump,
  header,
  testId,
  pinNonce,
  keepListWhenEmpty = false,
  rowClassName = "mx-auto w-full max-w-3xl px-4 pb-8",
  scrollerClassName,
}: VirtualConversationProps) {
  const virtuosoRef = useRef<VirtuosoHandle>(null)
  const [atBottom, setAtBottom] = useState(true)
  // Following the bottom: on while the reader is at the bottom or jumped there,
  // off once they scroll up (wheel, touch, keys, or a scrollbar press that moves
  // the view up), or search jumps to a turn. While on,
  // growth Virtuoso does not follow by itself (a row measured after the jump,
  // the footer under the last turn) still keeps the thread at its end.
  const following = useRef(true)
  const [scroller, setScroller] = useState<HTMLElement | null>(null)
  const scrollerElement = useRef<HTMLElement | null>(null)
  scrollerElement.current = scroller
  const followBottom = useCallback(() => {
    const el = scrollerElement.current
    if (following.current && el && el.scrollHeight - el.scrollTop - el.clientHeight > 1) el.scrollTop = el.scrollHeight
  }, [])
  useEffect(() => {
    if (!scroller) return
    const stop = () => { following.current = false }
    const onWheel = (event: WheelEvent) => { if (event.deltaY < 0) stop() }
    const onKey = (event: KeyboardEvent) => { if (["ArrowUp", "PageUp", "Home"].includes(event.key)) stop() }
    // A drag on the scrollbar or a click on its track sends only scroll
    // events. A press there targets the scroller itself, a press on content
    // targets a child. While such a press is held, let go only once the view
    // actually moves up: a click on the thumb at the bottom keeps following
    // (Virtuoso would not report the bottom again to turn it back on).
    // Reaching the end again turns following back on (onAtBottom).
    let held: number | null = null
    const onPointerDown = (event: PointerEvent) => { if (event.target === scroller) held = scroller.scrollTop }
    const release = () => { held = null }
    const onScroll = () => {
      if (held === null) return
      if (scroller.scrollTop < held) stop()
      held = scroller.scrollTop
    }
    scroller.addEventListener("wheel", onWheel, { passive: true })
    scroller.addEventListener("touchmove", stop, { passive: true })
    scroller.addEventListener("keydown", onKey)
    scroller.addEventListener("pointerdown", onPointerDown)
    scroller.addEventListener("scroll", onScroll, { passive: true })
    window.addEventListener("pointerup", release)
    window.addEventListener("pointercancel", release)
    // Virtuoso's viewport box is height: 100% of the scroller and never
    // grows; the scroll height comes from its children (the item list with
    // its padding for unmounted rows, the header, the footer). Watch those,
    // and the scroller: a taller composer or a shorter window shrinks it.
    let observer: ResizeObserver | undefined
    let children: MutationObserver | undefined
    const viewport = scroller.firstElementChild
    if (viewport && typeof ResizeObserver !== "undefined") {
      const resize = new ResizeObserver(() => followBottom())
      observer = resize
      const watch = () => { for (const child of Array.from(viewport.children)) resize.observe(child) }
      watch()
      resize.observe(scroller)
      if (typeof MutationObserver !== "undefined") {
        children = new MutationObserver(watch)
        children.observe(viewport, { childList: true })
      }
    }
    return () => {
      scroller.removeEventListener("wheel", onWheel)
      scroller.removeEventListener("touchmove", stop)
      scroller.removeEventListener("keydown", onKey)
      scroller.removeEventListener("pointerdown", onPointerDown)
      scroller.removeEventListener("scroll", onScroll)
      window.removeEventListener("pointerup", release)
      window.removeEventListener("pointercancel", release)
      observer?.disconnect()
      children?.disconnect()
    }
  }, [scroller, followBottom])
  const onAtBottom = useCallback((bottom: boolean) => {
    if (bottom) following.current = true
    setAtBottom(bottom)
  }, [])
  const scrollerRef = useCallback((el: HTMLElement | Window | null) => setScroller(el instanceof HTMLElement ? el : null), [])

  // Key rows by turn id so session swaps and history reloads never recycle
  // a row's measured height for a different turn.
  const computeItemKey = useMemo(() => {
    return (index: number) => turns[index]?.id ?? index
  }, [turns])

  // Search asks the thread for a turn it does not draw (V12): scroll it into the viewport.
  const turnsRef = useRef(turns)
  turnsRef.current = turns
  useEffect(() => onRevealThreadTurn(sessionId, (turnId) => {
    const index = turnsRef.current.findIndex((turn) => turn.id === turnId)
    if (index < 0) return
    following.current = false
    virtuosoRef.current?.scrollToIndex({ index, align: "center" })
  }), [sessionId])
  useAnnounceTurns(sessionId, turns)

  // A link to a message puts it in the middle of the view: stop following, or the next text takes the reader to the end.
  useEffect(() => {
    const release = (event: Event) => {
      if ((event as CustomEvent<{ sessionId?: string }>).detail?.sessionId === sessionId) following.current = false
    }
    window.addEventListener(MESSAGE_ANCHOR_EVENT, release)
    return () => window.removeEventListener(MESSAGE_ANCHOR_EVENT, release)
  }, [sessionId])

  // The way back to the latest: the last turn's end, then the very bottom
  // (the footer under it), once the rows it skipped past are measured. At the
  // bottom, followOutput keeps following the reply.
  const jumpToEnd = useCallback(() => {
    following.current = true
    const list = virtuosoRef.current
    if (!list || !turnsRef.current.length) return
    list.scrollToIndex({ index: turnsRef.current.length - 1, align: "end" })
    requestAnimationFrame(() => requestAnimationFrame(() => {
      if (following.current && list === virtuosoRef.current) followBottom()
    }))
  }, [followBottom])

  // The send acknowledgement can precede the optimistic row. Re-arm
  // immediately so later measurements and streamed text keep following.
  const pinSeen = useRef(pinNonce)
  useEffect(() => {
    if (pinNonce === pinSeen.current) return
    pinSeen.current = pinNonce
    if (pinNonce !== undefined) jumpToEnd()
  }, [pinNonce, jumpToEnd])

  if (turns.length === 0 && !historyLoading && !keepListWhenEmpty) {
    return (
      <div className="relative flex min-h-0 flex-1 flex-col overflow-y-auto" role="log">
        <ConversationEmptyState
          className="h-auto flex-1"
          icon={<Bot className="h-12 w-12" />}
          title={canChat ? "Start a conversation" : "Agent shared for discovery"}
          description={canChat ? (agentName ? `Send a message to ${agentName}` : "Send a message or pick a suggestion below") : "Chat has not been shared with you."}
        />
        <VirtuosoFooter context={{ footer }} />
      </div>
    )
  }

  return (
    <div className="relative flex-1 min-h-0" role="log" data-testid={testId} {...{ [THREAD_SESSION_ATTR]: sessionId }}>
      <Virtuoso
        key={sessionId}
        ref={virtuosoRef}
        data={turns}
        computeItemKey={computeItemKey}
        // Keep following new output only when already at the bottom; smooth
        // while streaming so token growth doesn't judder.
        followOutput={(isAtBottom) => (isAtBottom ? (isStreaming ? "smooth" : "auto") : false)}
        atBottomStateChange={onAtBottom}
        scrollerRef={scrollerRef}
        totalListHeightChanged={followBottom}
        // Virtuoso goes there a few frames after the rows are measured, so
        // possibly after followBottom: it has to be the last turn's end, not
        // its start, or a chat with a long last reply opens at the reply's top.
        initialTopMostItemIndex={{ index: "LAST", align: "end" }}
        increaseViewportBy={{ top: 600, bottom: 600 }}
        className={scrollerClassName ? `h-full ${scrollerClassName}` : "h-full"}
        context={{ footer, header }}
        components={VIRTUOSO_COMPONENTS}
        itemContent={(idx, turn) => (
          <div className={rowClassName}>
            {renderTurn ? renderTurn(turn, idx) : <TurnRenderer
              turn={turn}
              workspaceId={workspaceId}
              entityCards={renderEntityCards?.(turn)}
              onCopy={onCopy}
              onFileClick={onFileClick}
              isLastAssistant={turn.role === "assistant" && idx === turns.length - 1}
              onRegenerate={turn.role === "assistant" && idx === turns.length - 1 && !isStreaming ? onRegenerate : undefined}
              onSendAgain={sendAgain?.turnId === turn.id ? sendAgain.run : undefined}
              sendAgainLabel={sendAgain?.turnId === turn.id ? sendAgain.label : undefined}
              onEditUserMessage={onEditUserMessage}
              animateAfter={animateAfter}
              agentId={agentId}
              chatId={sessionId}
              resolveAuthorName={resolveAuthorName}
              resolveAskProvenance={resolveAskProvenance}
            />}
          </div>
        )}
      />
      {renderJump ? renderJump({ atBottom, jump: jumpToEnd }) : !atBottom && (
        <Button
          className="absolute bottom-4 left-1/2 -translate-x-1/2 rounded-full"
          onClick={jumpToEnd}
          size="icon"
          type="button"
          variant="outline"
          aria-label="Scroll to bottom"
        >
          <ArrowDownIcon className="size-4" />
        </Button>
      )}
    </div>
  )
}
