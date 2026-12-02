"use client"

import { useEffect, useState } from "react"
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

export interface V5WorkingProps {
  /** One sentence from the run's activity: "Working on it…", "Reading Loan book.xlsx…". */
  label: string
  /** When the run started; the line shows the seconds since. Omit to leave time out. */
  startedAt?: Date
  /** Tokens reported so far. Never announced — only drawn. */
  tokens?: number
  /** Stop was pressed and the server has not confirmed it yet. */
  stopping?: boolean
}

/**
 * The agent is working (PRD V4, state "Agent pracuje"): the Crewship sail and
 * one muted status line. It replaces the agent's ringed face and the dots.
 *
 * The line is not a live region: it ticks every second and would be read out
 * every second. The thread's announcer says "working" and "finished" once.
 */
export function V5Working({ label, startedAt, tokens, stopping = false }: V5WorkingProps) {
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
  const meta = startedAt ? liveMeta(Math.max(0, now - Math.min(startedAt.getTime(), firstSeen)), tokens) : ""
  return (
    <div className="flex min-w-0 items-center gap-2 py-1 text-label text-muted-foreground" data-testid="v5-working">
      <V5Sail running />
      <span className="min-w-0 truncate">{reduced ? label : <Shimmer duration={1.6}>{label}</Shimmer>}</span>
      {meta && <span className="shrink-0 tabular-nums" aria-hidden="true">{meta}</span>}
    </div>
  )
}
