"use client"

import { useEffect, useState } from "react"

/** An opening shorter than this says nothing: a line that comes and goes at once only flickers. */
export const OPENING_TEXT_MS = 400

/** True once `waiting` lasted long enough to say so. */
export function useLongWait(waiting: boolean): boolean {
  const [long, setLong] = useState(false)
  useEffect(() => {
    if (!waiting) return
    const timer = setTimeout(() => setLong(true), OPENING_TEXT_MS)
    return () => { clearTimeout(timer); setLong(false) }
  }, [waiting])
  return waiting && long
}
