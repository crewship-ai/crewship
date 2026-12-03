"use client"

import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip"
import { contextTokensOf, type ContextReport } from "@/lib/chat-v5-api"

/** "9.2k" / "200k" / "640". */
export function formatTokens(n: number): string {
  if (n < 1000) return String(Math.round(n))
  const k = n / 1000
  return `${k < 10 ? k.toFixed(1).replace(/\.0$/, "") : Math.round(k)}k`
}

/**
 * The tooltip of the meter: how much context the model read, its share of
 * the window, and whether older messages are summarised. A figure the
 * runtime measured on the last model call is stated as it is; an estimate
 * (no measured call, or a Codex sum over a turn's calls) says "About". With
 * no known window there is no share, only the token count.
 */
export function contextMeterText(report: ContextReport): string {
  const { tokens, measured } = contextTokensOf(report)
  const amount = `${measured ? "" : "About "}${formatTokens(tokens)}`
  const size = report.window_tokens > 0
    ? `${amount} of ${formatTokens(report.window_tokens)} tokens of context (${Math.min(100, Math.round((tokens / report.window_tokens) * 100))}%).`
    : `${amount} tokens of context. The model's window size is not known, so there is no percentage.`
  const older = report.summarized ? " Older messages are summarised for the agent." : report.dropped_messages > 0 ? " The oldest messages no longer reach the agent." : ""
  return `${size}${older} ${measured ? "Measured on the model's last call." : "Estimated from the last run."}`
}

const R = 6
const CIRC = 2 * Math.PI * R

/**
 * PRD V14: how full the agent's context was on the last run, next to the
 * composer's model label. A small ring with the share of the model's window;
 * the tooltip spells it out.
 */
export function V5ContextMeter({ report }: { report: ContextReport | null | undefined }) {
  if (!report) return null
  const { tokens } = contextTokensOf(report)
  if (tokens <= 0) return null
  const share = report.window_tokens > 0 ? Math.min(1, tokens / report.window_tokens) : null
  const text = contextMeterText(report)
  const tone = share !== null && share >= 0.9 ? "text-destructive" : share !== null && share >= 0.7 ? "text-warn" : "text-muted-foreground"
  return (
    <TooltipProvider delayDuration={300}>
      <Tooltip>
        <TooltipTrigger asChild>
          <button type="button" aria-label={text} data-testid="v5-context-meter" data-measured={String(contextTokensOf(report).measured)}
            className={`inline-flex items-center gap-1 rounded-md px-1 tabular-nums ${tone} focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50`}>
            <svg viewBox="0 0 16 16" className="size-3.5" aria-hidden="true">
              <circle cx="8" cy="8" r={R} fill="none" stroke="currentColor" strokeOpacity="0.25" strokeWidth="2" />
              {share !== null && (
                <circle cx="8" cy="8" r={R} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"
                  strokeDasharray={`${CIRC * share} ${CIRC}`} transform="rotate(-90 8 8)" />
              )}
            </svg>
            {/* 04: "78% of memory used"; a phone keeps the figure only. */}
            <span data-testid="v5-context-meter-label">{share !== null ? <>{Math.round(share * 100)}%<span className="max-sm:hidden"> of memory used</span></> : formatTokens(tokens)}</span>
          </button>
        </TooltipTrigger>
        <TooltipContent className="max-w-64">{text}</TooltipContent>
      </Tooltip>
    </TooltipProvider>
  )
}
