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

/**
 * When this page saw the chat start working, kept by the thread rather than by
 * the working line. The line is a different element before the reply has a
 * turn (the pending mark) and inside the reply's turn, and the reply's turn is
 * re-keyed when a history read swaps its live id for the saved one; each of
 * those mounts a new line. A clock kept by the line restarted at every such
 * mount and, with the server's time ahead of the browser's, read "1 s" for the
 * whole run. Kept here, the count survives them; it restarts only for a new
 * run (`scope` changes, or the chat was idle for longer than a blip).
 */
export function useWorkingSince(scope: string, active: boolean): number | undefined {
  const clock = useRef<{ scope: string; since: number; idleSince: number | null } | null>(null)
  const now = Date.now()
  const known = clock.current
  if (!active) {
    if (known && known.idleSince === null) known.idleSince = now
    return undefined
  }
  if (!known || known.scope !== scope || (known.idleSince !== null && now - known.idleSince > WORKING_GAP_MS)) {
    clock.current = { scope, since: now, idleSince: null }
  } else {
    known.idleSince = null
  }
  return clock.current!.since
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
  /** When the thread saw this run start (useWorkingSince); survives the line remounting. */
  seenAt?: number
}

/**
 * The agent is working (PRD V4, state "Agent pracuje"): the Crewship sail and
 * one muted status line. It replaces the agent's ringed face and the dots.
 *
 * The line is not a live region: it ticks every second and would be read out
 * every second. The thread's announcer says "working" and "finished" once.
 */
export function V5Working({ label, startedAt, tokens, stopping = false, seenAt }: V5WorkingProps) {
  const now = useNow(!stopping && !!startedAt)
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
  const meta = startedAt ? liveMeta(Math.max(0, now - Math.min(startedAt.getTime(), seenAt ?? firstSeen)), tokens) : ""
  return (
    <div className="flex min-w-0 items-center gap-2 py-1 text-label text-muted-foreground" data-testid="v5-working">
      <V5Sail running />
      <span className="min-w-0 truncate">{reduced ? label : <Shimmer duration={1.6}>{label}</Shimmer>}</span>
      {meta && <span className="shrink-0 tabular-nums" aria-hidden="true">{meta}</span>}
    </div>
  )
}
