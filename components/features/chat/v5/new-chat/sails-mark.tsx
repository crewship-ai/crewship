"use client"

import { MARK_GEOMETRY, MARK_SAILS } from "@/lib/brand-mark"
import { cn } from "@/lib/utils"

/** Fly-in per sail (staggered), then the swell starts once the sails have landed. */
const FLY_MS = 700
const FLY_STAGGER_MS = 120
const SWELL_STAGGER_MS = 350

/**
 * The Crewship sails (PRD N1): each sail flies in from above, one after the
 * other, then swells about its own foot. The fly-in animates `translate` and
 * `opacity`, the swell `transform`, so the two never fight. CSS only; under
 * prefers-reduced-motion the mark is still and fully drawn. Decorative:
 * hidden from assistive technology.
 */
export function SailsMark({ className }: { className?: string }) {
  return (
    <svg viewBox={`0 0 ${MARK_GEOMETRY.width} ${MARK_GEOMETRY.height}`} aria-hidden data-testid="sails-mark" className={cn("v5-sails text-primary", className)} fill="currentColor">
      <style>{`
        @keyframes v5-sail-in { from { translate: 0 -38%; opacity: 0; } to { translate: 0 0; opacity: 1; } }
        @keyframes v5-sail-swell { 0%, 100% { transform: rotate(0deg) scaleY(1); } 50% { transform: rotate(-2.2deg) scaleY(1.025); } }
        .v5-sails path { transform-box: view-box; animation-name: v5-sail-in, v5-sail-swell; animation-duration: ${FLY_MS}ms, 4.8s;
          animation-timing-function: cubic-bezier(0.22, 1, 0.36, 1), ease-in-out; animation-iteration-count: 1, infinite; animation-fill-mode: both, none; }
        @media (prefers-reduced-motion: reduce) { .v5-sails path { animation: none; } }
      `}</style>
      {MARK_SAILS.map((d, i) => {
        const fly = i * FLY_STAGGER_MS
        const swell = FLY_MS + (MARK_SAILS.length - 1) * FLY_STAGGER_MS + i * SWELL_STAGGER_MS
        return <path key={i} d={d} data-sail={i}
          style={{ transformOrigin: `${MARK_GEOMETRY.feet[i] ?? MARK_GEOMETRY.cx}px ${MARK_GEOMETRY.baseline}px`, animationDelay: `${fly}ms, ${swell}ms` }} />
      })}
    </svg>
  )
}
