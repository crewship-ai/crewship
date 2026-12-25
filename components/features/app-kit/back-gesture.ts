"use client"

import { useEffect, useRef } from "react"

/** Android closes with its Back gesture what a CloseWatcher watches. Other browsers have the button and Escape. */
export function useBackGesture(close: () => void) {
  const latest = useRef(close)
  useEffect(() => { latest.current = close })
  useEffect(() => {
    const Watcher = (window as { CloseWatcher?: new () => EventTarget & { destroy: () => void } }).CloseWatcher
    if (!Watcher) return
    const watcher = new Watcher()
    watcher.addEventListener("close", () => latest.current())
    return () => watcher.destroy()
  }, [])
}
