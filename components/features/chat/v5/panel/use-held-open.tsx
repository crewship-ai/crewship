"use client"

import { useCallback, useRef, useState } from "react"

type Result = { sheet: string } | { page: string } | { app: string; source?: string }

/** Saving or closing the current editor never implicitly accepts a result. */
export function useHeldOpen(scope: string, empty: () => boolean, open: (file: Result & { manual: boolean }) => void) {
  const latest = useRef(open)
  latest.current = open
  const [held, setHeld] = useState<{ scope: string; file: Result } | null>(null)
  if (held && held.scope !== scope) setHeld(null)
  const suggest = useCallback((file: Result) => {
    if (!empty()) { setHeld({ scope, file }); return }
    setHeld(null)
    latest.current({ ...file, manual: false })
  }, [scope, empty])
  const file = held?.scope === scope ? held.file : null
  const label = file && ("sheet" in file ? "Sheet" : "page" in file ? "document" : "App")
  const action = file && <div role="status" className="flex items-center gap-2 text-sm">
    The agent updated {label === "App" ? "an App" : label === "Sheet" ? "a Sheet" : "a document"}.
    <button type="button" className="underline coarse:min-h-[44px]" onClick={() => {
      setHeld(null)
      latest.current({ ...file, manual: true })
    }}>Open {label} result</button>
    <button type="button" className="coarse:min-h-[44px]" aria-label="Dismiss result" onClick={() => setHeld(null)}>×</button>
  </div>
  return { suggest, action }
}
