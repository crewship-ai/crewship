"use client"

import { useEffect, useRef, useState } from "react"

/**
 * The thread's one polite live region (PRD V16, ch. 8): it says when the
 * agent starts and when its reply is complete or stopped — never a token or a
 * growing sentence.
 */
export function V5RunAnnouncer({ streaming, stopped = false, agentName }: { streaming: boolean; stopped?: boolean; agentName?: string }) {
  const who = agentName?.trim() || "The agent"
  const [message, setMessage] = useState("")
  const was = useRef(streaming)
  useEffect(() => {
    if (streaming && !was.current) setMessage(`${who} is working.`)
    if (!streaming && was.current) setMessage(stopped ? `${who} stopped.` : `${who} finished the reply.`)
    was.current = streaming
  }, [streaming, stopped, who])
  return <div role="status" aria-live="polite" aria-atomic="true" className="sr-only" data-testid="v5-run-announcer">{message}</div>
}
