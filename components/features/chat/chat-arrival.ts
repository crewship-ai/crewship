"use client"

import { useLayoutEffect, useRef, useState } from "react"
import { useSearchParams } from "next/navigation"

const KEY = "crewshipChatArrival"
let count = 0
let current: string | null = null

/** The history state of an address Chat writes itself: a choice made inside the open chat, not an arrival. */
export function chatHistoryState(): Record<string, string> | null {
  return current === null ? null : { [KEY]: current }
}

/**
 * Which arrival at Chat the address belongs to; the page's state is keyed on it.
 *
 * A link to /chat/<agent> opened from inside Chat keeps the page mounted, and
 * with it the previous agent's list, selection and an already used `?prompt=`.
 * Such a link starts the page afresh, as opening it in a new tab does. Choices
 * made in the page itself carry the arrival in their history entry, so they,
 * and Back between them, change nothing here.
 */
export function useChatArrival(): string {
  const params = useSearchParams()
  const [arrival, setArrival] = useState(() => `${Date.now()}-${++count}`)
  const seen = useRef<{ arrival: string; path: string; handoff: string } | null>(null)
  useLayoutEffect(() => {
    const path = window.location.pathname
    const query = new URLSearchParams(window.location.search)
    const handoff = ["prompt", "page", "propose"].map(name => query.get(name) ?? "").join("\n").trim()
    const tag: unknown = window.history.state?.[KEY]
    const last = seen.current
    let next = arrival
    if (last) {
      if (typeof tag === "string") next = tag
      else if (path !== last.path || handoff && handoff !== last.handoff) next = `${Date.now()}-${++count}`
      else next = last.arrival
    }
    seen.current = { arrival: next, path, handoff }
    current = next
    if (tag !== next) window.history.replaceState({ ...window.history.state, [KEY]: next }, "")
    if (next !== arrival) setArrival(next)
  }, [params]) // eslint-disable-line react-hooks/exhaustive-deps -- one decision per address
  useLayoutEffect(() => () => { current = null }, [])
  return arrival
}
