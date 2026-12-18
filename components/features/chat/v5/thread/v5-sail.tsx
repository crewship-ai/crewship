"use client"

import { useEffect, useRef } from "react"
import { useReducedMotionConfig } from "motion/react"
import { MARK_GEOMETRY, MARK_SAILS } from "@/lib/brand-mark"
import { SAILS } from "@/components/branding/animated-mark"
import { cn } from "@/lib/utils"

/** The prototype scales the panel motion up so it still reads at 20 px. */
const SPEED = 4.2
const AMP = { bob: 0.05, swell: 0.07, heel: 6 }

/**
 * The Crewship mark as the chat's working mark (PRD V4, R2): the same three
 * sails `AnimatedMark` draws, moving on the same co-prime periods, small
 * enough to sit in front of one status line.
 *
 * SVG, not canvas: at 20 px a canvas needs its own DPR handling for three
 * paths. The fill is the fixed brand blue (`--mark`), never the accent. With reduced
 * motion (the app's setting or the OS) the sails hold still.
 */
export function V5Sail({ size = 20, running = false, className }: { size?: number; running?: boolean; className?: string }) {
  const ref = useRef<SVGSVGElement>(null)
  const reduced = useReducedMotionConfig() ?? false
  const animate = running && !reduced

  useEffect(() => {
    const svg = ref.current
    if (!svg) return
    const groups = Array.from(svg.querySelectorAll<SVGGElement>("g[data-sail]"))
    if (!animate) {
      groups.forEach((g) => g.removeAttribute("transform"))
      return
    }
    if (typeof requestAnimationFrame !== "function") return
    let frame = 0
    const G = MARK_GEOMETRY
    const tick = (ts: number) => {
      const now = ts * SPEED
      groups.forEach((g, i) => {
        const w = SAILS[i] ?? SAILS[SAILS.length - 1]
        const foot = G.feet[i] ?? G.cx
        const bob = Math.sin((now / w.bob) * Math.PI * 2 + w.phase) * G.height * AMP.bob
        const sc = 1 + Math.sin((now / w.swell) * Math.PI * 2 + w.phase * 1.3) * AMP.swell
        const heel = Math.sin((now / w.heel) * Math.PI * 2 + w.phase * 0.7) * AMP.heel
        g.setAttribute(
          "transform",
          `translate(0 ${bob.toFixed(1)}) rotate(${heel.toFixed(2)} ${foot} ${G.baseline}) translate(${foot} ${G.baseline}) scale(${sc.toFixed(4)}) translate(${-foot} ${-G.baseline})`,
        )
      })
      frame = requestAnimationFrame(tick)
    }
    frame = requestAnimationFrame(tick)
    return () => cancelAnimationFrame(frame)
  }, [animate])

  return (
    <svg
      ref={ref}
      viewBox="-60 -60 920 870"
      width={size}
      height={size}
      aria-hidden="true"
      data-testid="v5-sail"
      data-running={animate ? "true" : "false"}
      className={cn("shrink-0 fill-mark", className)}
    >
      {MARK_SAILS.map((d, i) => (
        <g key={i} data-sail={i}>
          <path d={d} />
        </g>
      ))}
    </svg>
  )
}
