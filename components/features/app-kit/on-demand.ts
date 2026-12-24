"use client"

import { useState } from "react"

/**
 * Code that is only fetched once somebody asks for it. On a weak signal that
 * can fail; the App around it stays, and asking again tries again.
 */
export function useOnDemand<T>(load: () => Promise<T>): { code: T | undefined; failed: boolean; start: () => void } {
  // In an object: a component is a function, which a setter would call.
  const [loaded, setLoaded] = useState<{ code: T }>()
  const [failed, setFailed] = useState(false)
  const start = () => {
    if (loaded) return
    setFailed(false)
    load().then(code => setLoaded({ code }), () => setFailed(true))
  }
  return { code: loaded?.code, failed, start }
}
