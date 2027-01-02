"use client"

import * as React from "react"

import { cn } from "@/lib/utils"
import type { ValueBasis } from "./freshness"
import { usePanelLook } from "./panel-look"

/**
 * The value region. `data-basis` records the §9b.4 distinction in the DOM:
 * `measured` is a number we looked up (including `0`), `none` is the em dash.
 *
 * `dimmed` is the whole of the stale treatment — the value never renders as if
 * it were current, and the age rides beside it.
 */
export function PanelValue({
  basis,
  dimmed = false,
  tone = "normal",
  className,
  children,
}: {
  basis: ValueBasis
  dimmed?: boolean
  tone?: "normal" | "destructive" | "muted"
  className?: string
  children: React.ReactNode
}) {
  // On a page the line under the value says how old it is; grey would read as
  // switched off.
  const look = usePanelLook()
  const fades = dimmed && !(look === "page" && basis === "measured")
  return (
    <div
      data-slot="panel-value"
      data-basis={basis}
      className={cn(
        tone === "destructive" && "text-destructive",
        tone === "muted" && "text-muted-foreground-soft",
        fades && "opacity-60",
        className,
      )}
    >
      {children}
    </div>
  )
}
