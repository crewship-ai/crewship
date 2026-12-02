"use client"

import { useEffect, useState } from "react"
import { Skeleton } from "@/components/ui/skeleton"

/** How long a history read may take before the thread shows its skeleton (PRD ch. 7). */
export const V5_SKELETON_DELAY_MS = 2000

const BONE = "motion-reduce:animate-none"

/**
 * Loading history (PRD ch. 7): nothing for the first 2 s, so a fast read
 * never flashes, then the shape of a conversation (a message on the right,
 * an answer on the left) until the turns arrive. The pulse stops under
 * reduced motion; screen readers hear one "Loading conversation…".
 */
export function V5ThreadSkeleton() {
  const [shown, setShown] = useState(false)
  useEffect(() => {
    const timer = setTimeout(() => setShown(true), V5_SKELETON_DELAY_MS)
    return () => clearTimeout(timer)
  }, [])
  if (!shown) return null
  return (
    <div data-testid="v5-thread-skeleton" className="flex flex-col gap-6">
      <p role="status" className="sr-only">Loading conversation…</p>
      {[0, 1].map((i) => (
        <div key={i} aria-hidden="true" className="flex flex-col gap-6">
          <div className="flex justify-end"><Skeleton className={`${BONE} h-10 w-2/5 rounded-[var(--bubble-radius)]`} /></div>
          <div className="flex flex-col gap-2">
            <Skeleton className={`${BONE} h-3.5 w-11/12`} />
            <Skeleton className={`${BONE} h-3.5 w-4/5`} />
            <Skeleton className={`${BONE} h-3.5 w-3/5`} />
          </div>
        </div>
      ))}
    </div>
  )
}
