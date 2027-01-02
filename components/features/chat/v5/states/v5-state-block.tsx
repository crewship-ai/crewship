"use client"

import type { LucideIcon } from "lucide-react"
import { textOf, useShortNotice } from "@/components/layout/short-room-notices"
import { cn } from "@/lib/utils"

/**
 * The one shape every v5 run state takes in the thread (PRD ch. 7): an icon
 * tile, one bold sentence, at most one muted sentence, and its actions. A
 * state is said here once — never again as a toast, a banner and a badge.
 */
export function V5StateBlock({
  icon: Icon,
  tone = "neutral",
  title,
  children,
  actions,
  role = "status",
  testId,
  sharesLine = false,
}: {
  icon: LucideIcon
  tone?: "neutral" | "warn"
  title: React.ReactNode
  children?: React.ReactNode
  actions?: React.ReactNode
  role?: "status" | "alert" | "group"
  testId?: string
  /** Above the message box: with little room it is one line, shared with the app's banner (short-room-notices.tsx). */
  sharesLine?: boolean
}) {
  const text = sharesLine ? textOf(children) : ""
  const { closed, covered, line, toggle } = useShortNotice(sharesLine ? { kind: "block", name: textOf(title), text } : null)
  if (covered) return null
  const block = (
    <div
      role={role}
      data-testid={testId}
      data-tone={tone}
      className={cn(
        "flex items-start gap-3 rounded-xl border p-4 max-sm:flex-col",
        tone === "warn" ? "border-warn/30 bg-chip-warn-bg" : "bg-background",
        sharesLine && "min-w-0 flex-1",
        closed && "items-center gap-2 px-3 py-1.5 max-sm:flex-row",
      )}
    >
      <span className={cn("grid size-8 shrink-0 place-items-center rounded-lg border", closed && "size-6", tone === "warn" ? "border-warn/30 text-chip-warn-fg" : "bg-muted text-chip-warn-fg")}>
        <Icon className="size-4" aria-hidden="true" />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <div className="text-body">
          <p className={cn("font-semibold text-foreground", closed && "truncate")}>{title}{closed && text && <span className="font-normal text-muted-foreground"> {text}</span>}</p>
          {!closed && children && <div className="text-muted-foreground">{children}</div>}
        </div>
        {!closed && actions && <div className="flex flex-wrap gap-2">{actions}</div>}
      </div>
    </div>
  )
  // The button stands beside the block: a control does not belong in a live region.
  return sharesLine ? <div className={cn("flex min-w-0 gap-1", closed ? "items-center" : "items-start")} {...line}>{block}{toggle}</div> : block
}
