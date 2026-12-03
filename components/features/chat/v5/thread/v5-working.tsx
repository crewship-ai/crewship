"use client"

import { useEffect, useRef, useState } from "react"
import { Shimmer } from "@/components/ai-elements/shimmer"
import { useReducedMotionConfig } from "motion/react"
import { V5Sail } from "./v5-sail"
import { liveMeta } from "./v5-turn-model"

/** A clock that ticks once a second while `active`. */
function useNow(active: boolean): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!active) return
    setNow(Date.now())
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [active])
  return now
}

/**
 * When this browser first saw a run start. `startedAt` is the server's time
 * for the message; a server clock ahead of the browser's put it in the future
 * and the line stayed at "1 s" for the whole run. The clock counts from the
 * earlier of the two: the server's time after a reload into a running turn,
 * this browser's own moment when the server's time has not happened yet here.
 * The mark lives for one run, so its mount is that moment; a message whose
 * time is swapped for the saved one mid-run does not restart the count.
 */
function useFirstSeen(): number {
  const [at] = useState(() => Date.now())
  return at
}

/** A pause shorter than this (a history read that briefly clears the stream) is the same run. */
const WORKING_GAP_MS = 1500

/** The thread's clock for the current run (useWorkingSince). */
export interface WorkingClock {
  /** When this page saw the run working. */
  since: number
  /**
   * This page saw the run start (the chat was idle here first): `since` is its
   * start, and an older time a message carries (the question being answered
   * again, the previous run's turn) is not this run's.
   */
  seenStart: boolean
}

/**
 * When this page saw the chat start working, kept by the thread rather than by
 * the working line. The line is a different element before the reply has a
 * turn (the pending mark) and inside the reply's turn, and the reply's turn is
 * re-keyed when a history read swaps its live id for the saved one; each of
 * those mounts a new line. A clock kept by the line restarted at every such
 * mount and, with the server's time ahead of the browser's, read "1 s" for the
 * whole run. Kept here, the count survives them. It restarts for a new run:
 * another `runId` than the one counted, or working again after the chat was
 * idle for longer than a blip.
 */
export function useWorkingSince(scope: string, active: boolean, runId?: string, idleKnown = true): WorkingClock | undefined {
  const clock = useRef<{ scope: string; since: number; idleSince: number | null; runId?: string; seenStart: boolean } | null>(null)
  // Whether this page has seen this chat idle (its history read): a run that starts after is one it saw start.
  const sawIdle = useRef<string | null>(null)
  const now = Date.now()
  const known = clock.current
  if (!active) {
    if (idleKnown) sawIdle.current = scope
    if (known && known.idleSince === null) known.idleSince = now
    return undefined
  }
  const newRun = !known || known.scope !== scope
    || (known.idleSince !== null && now - known.idleSince > WORKING_GAP_MS)
    || (runId !== undefined && known.runId !== undefined && runId !== known.runId)
  if (newRun) {
    clock.current = { scope, since: now, idleSince: null, runId, seenStart: sawIdle.current === scope }
  } else {
    known.idleSince = null
    if (runId !== undefined) known.runId = runId
  }
  return { since: clock.current!.since, seenStart: clock.current!.seenStart }
}

export interface V5WorkingProps {
  /** One sentence from the run's activity: "Working on it…", "Reading Loan book.xlsx…". */
  label: string
  /** When the run started; the line shows the seconds since. Omit to leave time out. */
  startedAt?: Date
  /** Tokens reported so far. Never announced — only drawn. */
  tokens?: number
  /** Stop was pressed and the server has not confirmed it yet. */
  stopping?: boolean
  /** The thread's clock for this run (useWorkingSince); survives the line remounting. */
  clock?: WorkingClock
}

/**
 * The agent is working (PRD V4, state "Agent pracuje"): the Crewship sail and
 * one muted status line. It replaces the agent's ringed face and the dots.
 *
 * The line is not a live region: it ticks every second and would be read out
 * every second. The thread's announcer says "working" and "finished" once.
 */
export function V5Working({ label, startedAt, tokens, stopping = false, clock }: V5WorkingProps) {
  const now = useNow(!stopping && (!!startedAt || !!clock))
  const firstSeen = useFirstSeen()
  const reduced = useReducedMotionConfig() ?? false
  if (stopping) {
    return (
      <div className="flex items-center gap-2 py-1 text-label text-muted-foreground" data-testid="v5-stopping">
        <V5Sail running={false} />
        <span>Stopping…</span>
      </div>
    )
  }
  // A run this page saw start counts from then; otherwise (a reload into a
  // running turn) from the earlier of the server's start and this page's first sight.
  const from = clock?.seenStart ? clock.since : startedAt ? Math.min(startedAt.getTime(), clock?.since ?? firstSeen) : clock?.since
  const meta = from !== undefined ? liveMeta(Math.max(0, now - from), tokens) : ""
  return (
    <div className="flex min-w-0 items-center gap-2 py-1 text-label text-muted-foreground" data-testid="v5-working">
      <V5Sail running />
      <span className="min-w-0 truncate">{reduced ? label : <Shimmer duration={1.6}>{label}</Shimmer>}</span>
      {meta && <span className="shrink-0 tabular-nums" aria-hidden="true">{meta}</span>}
    </div>
  )
}
