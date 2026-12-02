"use client"

import { MARK_GEOMETRY, MARK_SAILS } from "@/lib/brand-mark"
import { cn } from "@/lib/utils"

/**
 * The Crewship sails, each one swelling about its own foot (PRD N1). The
 * motion is CSS only and stops under prefers-reduced-motion, leaving the
 * mark still. Decorative: hidden from assistive technology.
 */
export function SailsMark({ className }: { className?: string }) {
  return (
    <svg viewBox={`0 0 ${MARK_GEOMETRY.width} ${MARK_GEOMETRY.height}`} aria-hidden data-testid="sails-mark" className={cn("v5-sails text-primary", className)} fill="currentColor">
      <style>{`
        @keyframes v5-sail-swell { 0%, 100% { transform: rotate(0deg) scaleY(1); } 50% { transform: rotate(-2.2deg) scaleY(1.025); } }
        .v5-sails path { transform-box: view-box; animation: v5-sail-swell 4.8s ease-in-out infinite; }
        @media (prefers-reduced-motion: reduce) { .v5-sails path { animation: none; } }
      `}</style>
      {MARK_SAILS.map((d, i) => (
        <path key={i} d={d} style={{ transformOrigin: `${MARK_GEOMETRY.feet[i] ?? MARK_GEOMETRY.cx}px ${MARK_GEOMETRY.baseline}px`, animationDelay: `${i * 0.35}s` }} />
      ))}
    </svg>
  )
}
