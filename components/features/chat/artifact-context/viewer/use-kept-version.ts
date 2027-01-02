"use client"
import { useLayoutEffect, useRef } from "react"

/** Says which version is still on screen in place of the one asked for, and null once none is or this view goes. */
export function useKeptVersion(kept: number | null, onKept: ((version: number | null) => void) | undefined) {
  const tell = useRef(onKept)
  tell.current = onKept
  useLayoutEffect(() => {
    if (kept === null) return
    tell.current?.(kept)
    return () => tell.current?.(null)
  }, [kept])
}
