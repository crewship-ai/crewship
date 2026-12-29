"use client"

import { useEffect, useRef, useState } from "react"

/** Keep the visible step current. Coalesce speech without queuing stale steps. */
export function AgentActivityLine({ text, saved }: { text?: string; saved?: boolean }) {
  const [speech, setSpeech] = useState("")
  const next = useRef(0)
  useEffect(() => {
    if (!text) { setSpeech(""); return }
    const say = () => {
      next.current = Date.now() + 3000
      setSpeech(text)
    }
    setSpeech("")
    const delay = next.current - Date.now()
    if (delay <= 0) { say(); return }
    const timer = setTimeout(say, delay)
    return () => clearTimeout(timer)
  }, [text])
  return <span className="block h-5 min-w-0 flex-1 truncate text-xs leading-5 text-muted-foreground">
    {text && <span aria-hidden="true" data-testid={saved ? "agent-change-note" : "agent-working"} title={text}>{text}</span>}
    <span className="sr-only" aria-live="polite" aria-atomic="true">{text === speech ? speech : ""}</span>
  </span>
}
