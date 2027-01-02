"use client"

import { useEffect, useRef, useState } from "react"
import { ArrowDown } from "lucide-react"
import { useStickToBottomContext } from "use-stick-to-bottom"

/**
 * The round "jump to latest" button above the composer (PRD V12), with the
 * number of messages that arrived while the reader was further up.
 */
export function V5JumpToLatest({ newCount, onJump }: { newCount: number; onJump: () => void }) {
  const label = newCount > 0 ? `Jump to latest · ${newCount} new ${newCount === 1 ? "message" : "messages"}` : "Jump to latest"
  return (
    <button
      type="button"
      // Keep focus in the message box: losing it brings the phone tab bar back over the reply.
      onMouseDown={(event) => event.preventDefault()}
      onClick={onJump}
      aria-label={label}
      title={label}
      data-testid="v5-jump-to-latest"
      className="absolute bottom-3 left-1/2 z-10 inline-flex size-9 -translate-x-1/2 items-center justify-center rounded-full border bg-background text-foreground shadow-md transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:size-[44px]"
    >
      <ArrowDown className="size-4" aria-hidden="true" />
      {newCount > 0 && (
        <span aria-hidden="true" className="absolute -right-1.5 -top-1.5 min-w-5 rounded-full bg-primary px-1 text-center text-micro font-semibold text-primary-foreground">
          {newCount > 99 ? "99+" : newCount}
        </span>
      )}
    </button>
  )
}

/**
 * Counts messages that arrived since the reader left the bottom. The count
 * resets when they are back at the bottom.
 */
export function useNewSinceAway(atBottom: boolean, messageCount: number): number {
  const baseline = useRef(messageCount)
  const [, force] = useState(0)
  useEffect(() => {
    if (atBottom) {
      baseline.current = messageCount
      force((n) => n + 1)
    }
  }, [atBottom, messageCount])
  return atBottom ? 0 : Math.max(0, messageCount - baseline.current)
}

/**
 * The button for the classic list (use-stick-to-bottom). That list already
 * keeps the reader's position when they scroll up during a stream: it follows
 * new output only while at the bottom.
 */
export function V5StickJump({ messageCount }: { messageCount: number }) {
  const { isAtBottom, scrollToBottom } = useStickToBottomContext()
  const newCount = useNewSinceAway(isAtBottom, messageCount)
  if (isAtBottom) return null
  return <V5JumpToLatest newCount={newCount} onJump={() => void scrollToBottom()} />
}
