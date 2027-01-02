"use client"

import { useEffect, useState } from "react"
import { modelRetrySecondsLeft, type ModelRetry } from "@/lib/chat-v5-api"
import { V5ModelRetry, type ModelRetryInfo } from "./v5-run-states"

const RUNTIME_NAMES: Record<string, string> = { claude_code: "Claude Code", codex: "Codex", opencode: "OpenCode" }

/** The server's model_retry (B3) as the v5 line's data. */
export function modelRetryInfo(retry: ModelRetry, now: Date = new Date()): ModelRetryInfo {
  const cause = [retry.status > 0 ? String(retry.status) : "", retry.reason.replace(/_/g, " ")].filter(Boolean).join(" · ")
  return {
    runtime: RUNTIME_NAMES[retry.runtime] ?? (retry.runtime || "The agent"),
    reason: cause || undefined,
    retryInSeconds: modelRetrySecondsLeft(retry, now),
    attempt: retry.attempt,
    maxAttempts: retry.maxAttempts,
  }
}

/** V5ModelRetry fed by the live event, counting down to the retry once a second. */
export function V5ModelRetryLive({ retry }: { retry: ModelRetry }) {
  const [now, setNow] = useState(() => new Date())
  useEffect(() => {
    setNow(new Date())
    if (!retry.retryAt && !retry.delayMs) return
    const id = window.setInterval(() => setNow(new Date()), 1000)
    return () => window.clearInterval(id)
  }, [retry])
  return <V5ModelRetry retry={modelRetryInfo(retry, now)} />
}
