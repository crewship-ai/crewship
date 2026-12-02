"use client"

import { useEffect, useState } from "react"
import { chatV5 } from "@/lib/feature-flags"

/**
 * Whether this page renders Chat v5. The build flag is known in the
 * prerendered HTML; the per-browser opt-in (localStorage, `?chat_v5=1`) is
 * read after mount, so the first client render matches the static export and
 * hydration does not diverge.
 */
export function useChatV5(): boolean {
  const [on, setOn] = useState(() => process.env.NEXT_PUBLIC_CHAT_V5 === "true")
  useEffect(() => {
    setOn(chatV5())
  }, [])
  return on
}
