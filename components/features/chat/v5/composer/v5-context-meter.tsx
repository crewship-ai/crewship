"use client"

import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip"
import { contextTokensOf, type ContextReport } from "@/lib/chat-v5-api"

/** "9.2k" / "200k" / "640". */
export function formatTokens(n: number): string {
  if (n < 1000) return String(Math.round(n))
  const k = n / 1000
  return `${k < 10 ? k.toFixed(1).replace(/\.0$/, "") : Math.round(k)}k`
}

/** The tooltip of the meter: the estimate, its share of the window, and whether older messages are summarised. */
export function contextMeterText(report: ContextReport): string {
  const { tokens, measured } = contextTokensOf(report)
  const size = report.window_tokens > 0
    ? `About ${formatTokens(tokens)} of ${formatTokens(report.window_tokens)} tokens of context (${Math.min(100, Math.round((tokens / report.window_tokens) * 100))}%).`
    : `About ${formatTokens(tokens)} tokens of context. The model's window is not known.`
  const older = report.summarized ? " Older messages are summarised for the agent." : report.dropped_messages > 0 ? " The oldest messages no longer reach the agent." : ""
  return `${size}${older} ${measured ? "As reported for the last run." : "Estimated from the last run."}`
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
          <button type="button" aria-label={text} data-testid="v5-context-meter"
            className={`inline-flex items-center gap-1 rounded-md px-1 tabular-nums ${tone} focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50`}>
            <svg viewBox="0 0 16 16" className="size-3.5" aria-hidden="true">
              <circle cx="8" cy="8" r={R} fill="none" stroke="currentColor" strokeOpacity="0.25" strokeWidth="2" />
              {share !== null && (
                <circle cx="8" cy="8" r={R} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"
                  strokeDasharray={`${CIRC * share} ${CIRC}`} transform="rotate(-90 8 8)" />
              )}
            </svg>
            <span>{share !== null ? `${Math.round(share * 100)}%` : formatTokens(tokens)}</span>
          </button>
        </TooltipTrigger>
        <TooltipContent className="max-w-64">{text}</TooltipContent>
      </Tooltip>
    </TooltipProvider>
  )
}
