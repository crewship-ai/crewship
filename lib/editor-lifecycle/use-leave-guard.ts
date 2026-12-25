"use client"

import { useEffect, type MutableRefObject } from "react"

/**
 * Asks before leaving only while leaving would lose work the server does not
 * hold. Reload and tab close get the browser-drawn prompt; in-app navigation is
 * the host's (the Pages editor route asks through `onDirtyChange`), which is
 * told the same answer and told false on unmount. The prompt cannot save
 * anything and is never described as if it could.
 *
 * `agreed`: set right before a reload the person already agreed to. It lets that one unload pass and
 * is used up by it, so a page that stays asks again.
 */
export function useLeaveGuard(losesWork: boolean, onDirtyChange?: (dirty: boolean) => void, agreed?: MutableRefObject<boolean>): void {
  useEffect(() => {
    if (!losesWork) return
    const warn = (event: BeforeUnloadEvent) => {
      if (agreed?.current) { agreed.current = false; return }
      event.preventDefault(); event.returnValue = ""
    }
    window.addEventListener("beforeunload", warn)
    return () => window.removeEventListener("beforeunload", warn)
  }, [losesWork, agreed])
  useEffect(() => {
    onDirtyChange?.(losesWork)
    return () => onDirtyChange?.(false)
  }, [losesWork, onDirtyChange])
}
