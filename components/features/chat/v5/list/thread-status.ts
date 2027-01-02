/**
 * The status subtitle under a session in the v5 list (PRD L3, L4).
 *
 * Only what the server already says, and nothing invented:
 *
 *  · Working… — the session's latest run is running (`running`, from
 *    `?states=1`); from an older server, the agent is RUNNING and this is its
 *    freshest session (`liveThreadIds`).
 *  · Asks you a question / Waiting for your approval / Interrupted · <day> —
 *    from the server's `pending_ask`, `pending_approval` and `interrupted_at`
 *    (see `serverThreadState`). A page may still pass `threadStates` to
 *    override them; without either the row falls back to its date.
 *  · from a routine — the server's `kind` (or mode+origin) says a routine
 *    wrote the session.
 *  · otherwise the date of the last activity.
 */

import { classifyThread, threadActivityAt } from "@/components/features/chat/chat-kind"
import type { ChatTreeThread } from "@/components/features/chat/chat-tree-data"
import { runHeldText } from "../composer/run-held"

/** A server-backed state for one session, supplied by the page when known. */
export type V5ThreadState =
  | { kind: "asks" }
  | { kind: "approval" }
  /** `at`: when the run was interrupted (ISO), from the server's record. */
  | { kind: "interrupted"; at?: string | null }
  /** The run preflight holds the agent here: no model credential, or a spent hard budget. */
  | { kind: "held"; reason: "missing_credential" | "budget_reached" }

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
  // A held run is waiting, not working: no pulse, and why.
  if (opts.state?.kind === "held") return { text: runHeldText(opts.state.reason), tone: "attention", pulse: false, unread }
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

export type V5AgentStatus = "running" | "held" | "error" | "waiting" | "idle"

/** The agent row's state: running and error come from the roster, waiting from the sessions' states. */
export function agentStatus(agentStatusValue: string | null | undefined, threads: ChatTreeThread[], states: Record<string, V5ThreadState> | undefined): V5AgentStatus {
  const s = (agentStatusValue ?? "").toUpperCase()
  if (states && threads.some((t) => states[t.id]?.kind === "held")) return "held"
  if (s === "RUNNING") return "running"
  if (s === "ERROR") return "error"
  if (states && threads.some((t) => { const k = states[t.id]?.kind; return k === "asks" || k === "approval" })) return "waiting"
  return "idle"
}

export const AGENT_STATUS_TEXT: Record<V5AgentStatus, string> = {
  running: "Working…",
  held: "Can't run",
  error: "Needs attention",
  waiting: "Waiting for you",
  idle: "",
}

/**
 * The state the server reported for a session (`?states=1`), or null when it
 * reported none. An approval outranks a question, and either outranks an
 * interruption: the first two wait for the viewer, the last is history.
 */
export function serverThreadState(thread: ChatTreeThread): V5ThreadState | null {
  // A held run outranks everything: nothing else can move until it can run.
  if (thread.held === "missing_credential" || thread.held === "budget_reached") return { kind: "held", reason: thread.held }
  if (thread.pending_approval) return { kind: "approval" }
  if (thread.pending_ask) return { kind: "asks" }
  if (thread.interrupted_at) return { kind: "interrupted", at: thread.interrupted_at }
  return null
}

/**
 * Which sessions are working now. When the server says per session
 * (`running`), that is the answer; for a server that does not, the agent's
 * RUNNING status on its freshest session (`fallback`) stands in.
 */
export function liveSessions(threads: ChatTreeThread[], fallback: Set<string>): Set<string> {
  if (!threads.some((t) => typeof t.running === "boolean")) return fallback
  return new Set(threads.filter((t) => t.running === true).map((t) => t.id))
}
