"use client"

import { useLayoutEffect, useRef } from "react"

/** Keep a question across renders, but withdraw it when its guard ends or changes owners. */
export function useLeaveQuestion(owner: boolean | object) {
  const signal = useRef<AbortSignal | null>(null)
  useLayoutEffect(() => {
    if (!owner) return
    const controller = new AbortController()
    signal.current = controller.signal
    return () => {
      signal.current = null
      controller.abort()
    }
  }, [owner])
  return signal
}
