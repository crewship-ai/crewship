/**
 * The status subtitle under a session in the v5 list (PRD L3, L4).
 *
 * Only what the server already says, and nothing invented:
 *
 *  · Working… — the agent is RUNNING and this is its freshest session. That is
 *    the one live signal the list endpoints carry (see `liveThreadIds`).
 *  · Asks you a question / Waiting for your approval / Interrupted · <day> —
 *    only when the page passes a server-backed state for the session
 *    (`V5ThreadState`, e.g. from the run state of O5 or pending decisions).
 *    The list endpoints do not carry them, so without that input the row
 *    falls back to its date.
 *  · from a routine — the server's `kind` (or mode+origin) says a routine
 *    wrote the session.
 *  · otherwise the date of the last activity.
 */

import { classifyThread, threadActivityAt } from "@/components/features/chat/chat-kind"
import type { ChatTreeThread } from "@/components/features/chat/chat-tree-data"

/** A server-backed state for one session, supplied by the page when known. */
export type V5ThreadState =
  | { kind: "asks" }
  | { kind: "approval" }
  /** `at`: when the run was interrupted (ISO), from the server's record. */
  | { kind: "interrupted"; at?: string | null }

export type V5SubtitleTone = "live" | "attention" | "muted"

export interface V5ThreadSubtitle {
  text: string
  tone: V5SubtitleTone
  /** Pulsing dot (running). */
  pulse: boolean
  /** Unread dot. */
  unread: boolean
}

const DAY = 86_400_000

/** "Today", "Yesterday", a weekday within the week, else "Dec 2". */
export function dayLabel(at: number, now: number): string {
  if (!Number.isFinite(at) || at <= 0) return ""
  const start = (t: number) => { const d = new Date(t); d.setHours(0, 0, 0, 0); return d.getTime() }
  const days = Math.round((start(now) - start(at)) / DAY)
  if (days <= 0) return "Today"
  if (days === 1) return "Yesterday"
  const date = new Date(at)
  if (days < 7) return date.toLocaleDateString("en-US", { weekday: "short" })
  return date.toLocaleDateString("en-US", { month: "short", day: "numeric", ...(date.getFullYear() !== new Date(now).getFullYear() ? { year: "numeric" } : {}) })
}

export function threadSubtitle(thread: ChatTreeThread, opts: { live: boolean; state?: V5ThreadState | null; now: number }): V5ThreadSubtitle {
  const unread = (thread.unread_count ?? 0) > 0
  if (opts.live) return { text: "Working…", tone: "live", pulse: true, unread }
  const day = dayLabel(threadActivityAt(thread), opts.now)
  const state = opts.state
  if (state?.kind === "asks") return { text: "Asks you a question", tone: "attention", pulse: false, unread }
  if (state?.kind === "approval") return { text: "Waiting for your approval", tone: "attention", pulse: false, unread }
  if (state?.kind === "interrupted") {
    const at = state.at ? Date.parse(state.at) : NaN
    const when = Number.isFinite(at) ? dayLabel(at, opts.now) : day
    return { text: when ? `Interrupted · ${when}` : "Interrupted", tone: "muted", pulse: false, unread }
  }
  if (classifyThread(thread) === "routine") return { text: day ? `${day} · from a routine` : "from a routine", tone: "muted", pulse: false, unread }
  return { text: day, tone: "muted", pulse: false, unread }
}

export type V5AgentStatus = "running" | "error" | "waiting" | "idle"

/** The agent row's state: running and error come from the roster, waiting from the sessions' states. */
export function agentStatus(agentStatusValue: string | null | undefined, threads: ChatTreeThread[], states: Record<string, V5ThreadState> | undefined): V5AgentStatus {
  const s = (agentStatusValue ?? "").toUpperCase()
  if (s === "RUNNING") return "running"
  if (s === "ERROR") return "error"
  if (states && threads.some((t) => { const k = states[t.id]?.kind; return k === "asks" || k === "approval" })) return "waiting"
  return "idle"
}

export const AGENT_STATUS_TEXT: Record<V5AgentStatus, string> = {
  running: "Working…",
  error: "Needs attention",
  waiting: "Waiting for you",
  idle: "",
}
