"use client"

import { useState } from "react"
import { ChevronDown } from "lucide-react"
import { fetchContextSummary, type ChatTarget, type ContextReport } from "@/lib/chat-v5-api"
import type { ChatTurn } from "@/hooks/use-chat"
import { cn } from "@/lib/utils"

export const SUMMARY_DIVIDER_TEXT = "Older messages are summarised for the agent"

/** The divider's second sentence (reference 04): nothing is lost, and why the agent reads a summary. */
export function summaryDividerNote(agentName?: string): string {
  return `The full messages stay in the history. ${agentName?.trim() || "The agent"} works from this summary to keep each reply fast and cheap.`
}

/**
 * Where the divider goes: before the first message the agent still reads in
 * full. The report counts the oldest messages it summarised or dropped; the
 * divider sits after that many people's and agent's messages, or at the top
 * when the thread on screen is shorter than that.
 */
export function summaryDividerIndex(turns: ChatTurn[], report: ContextReport | null | undefined): number | null {
  if (!report?.summarized) return null
  const older = report.summarized_messages + report.dropped_messages
  let seen = 0
  for (let i = 0; i < turns.length; i++) {
    const role = turns[i].role
    if (role !== "user" && role !== "assistant") continue
    if (seen === older) return i
    seen++
  }
  return 0
}

type SummaryState = { kind: "closed" } | { kind: "loading" } | { kind: "shown"; text: string } | { kind: "none" } | { kind: "error" }

/**
 * PRD V13: a quiet divider saying older messages reach the agent as a
 * summary. When the server kept that summary, the divider opens it (read on
 * request, GET …/context-summary).
 */
export function V5SummaryDivider({ target, report, agentName }: { target: ChatTarget; report: ContextReport; agentName?: string }) {
  const [state, setState] = useState<SummaryState>({ kind: "closed" })
  const open = state.kind !== "closed"
  const toggle = async () => {
    if (open) { setState({ kind: "closed" }); return }
    setState({ kind: "loading" })
    try {
      const summary = await fetchContextSummary(target)
      setState(summary.available && summary.summary ? { kind: "shown", text: summary.summary } : { kind: "none" })
    } catch {
      setState({ kind: "error" })
    }
  }
  const label = <span className="shrink-0">{SUMMARY_DIVIDER_TEXT}</span>
  return (
    <div className="flex flex-col gap-2" data-testid="v5-summary-divider">
      <div className="flex items-center gap-3 text-label text-muted-foreground">
        <span className="h-px flex-1 bg-border" aria-hidden="true" />
        {report.summary_available ? (
          <button type="button" aria-expanded={open} onClick={() => void toggle()}
            className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px]">
            {label}
            <ChevronDown className={cn("size-3.5 transition-transform", open && "rotate-180")} aria-hidden="true" />
          </button>
        ) : label}
        <span className="h-px flex-1 bg-border" aria-hidden="true" />
      </div>
      <p className="text-center text-label text-muted-foreground" data-testid="v5-summary-note">{summaryDividerNote(agentName)}</p>
      {state.kind === "loading" && <p role="status" className="text-center text-label text-muted-foreground">Loading the summary…</p>}
      {state.kind === "shown" && (
        <div className="rounded-lg bg-muted/50 px-3 py-2 text-label whitespace-pre-wrap text-muted-foreground" data-testid="v5-summary-text">{state.text}</div>
      )}
      {state.kind === "none" && <p className="text-center text-label text-muted-foreground">The summary is not available.</p>}
      {state.kind === "error" && <p role="alert" className="text-center text-label text-muted-foreground">The summary could not be loaded. Try again.</p>}
    </div>
  )
}
