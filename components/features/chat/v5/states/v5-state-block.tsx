"use client"

import type { LucideIcon } from "lucide-react"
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
}: {
  icon: LucideIcon
  tone?: "neutral" | "warn"
  title: React.ReactNode
  children?: React.ReactNode
  actions?: React.ReactNode
  role?: "status" | "alert" | "group"
  testId?: string
}) {
  return (
    <div
      role={role}
      data-testid={testId}
      data-tone={tone}
      className={cn(
        "flex items-start gap-3 rounded-xl border p-4 max-sm:flex-col",
        tone === "warn" ? "border-warn/30 bg-chip-warn-bg" : "bg-background",
      )}
    >
      <span className={cn("grid size-8 shrink-0 place-items-center rounded-lg border", tone === "warn" ? "border-warn/30 text-chip-warn-fg" : "bg-muted text-chip-warn-fg")}>
        <Icon className="size-4" aria-hidden="true" />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <div className="text-body">
          <p className="font-semibold text-foreground">{title}</p>
          {children && <div className="text-muted-foreground">{children}</div>}
        </div>
        {actions && <div className="flex flex-wrap gap-2">{actions}</div>}
      </div>
    </div>
  )
}
