"use client"

import type { ReactNode } from "react"
import { cn } from "@/lib/utils"

/**
 * The one frame every v5 thread card uses (Harbor 4 `.c5-card`): a bordered
 * block on the thread background, at most 520 px wide, with an icon tile, a
 * title and a muted line under it, then body and footer. Colours are design
 * tokens only.
 */
export type CardTone = "neutral" | "skill" | "routine" | "approval" | "question" | "done"

const TILE: Record<CardTone, string> = {
  neutral: "bg-muted text-muted-foreground",
  skill: "bg-gold/15 text-gold",
  routine: "bg-primary/10 text-primary",
  approval: "bg-primary/10 text-primary",
  question: "bg-primary/10 text-primary",
  done: "bg-success/15 text-success",
}

export function CardTile({ tone = "neutral", children }: { tone?: CardTone; children: ReactNode }) {
  return <span aria-hidden="true" className={cn("flex size-8 shrink-0 items-center justify-center rounded-lg [&_svg]:size-4", TILE[tone])}>{children}</span>
}

export function V5CardFrame({ label, tone = "neutral", icon, title, subtitle, trailing, children, footer, className, highlighted, testId, busy }: {
  /** Accessible name of the group. */
  label: string
  tone?: CardTone
  icon?: ReactNode
  title: ReactNode
  subtitle?: ReactNode
  trailing?: ReactNode
  children?: ReactNode
  footer?: ReactNode
  className?: string
  /** The question card is outlined in the accent, as it waits on the reader. */
  highlighted?: boolean
  testId?: string
  busy?: boolean
}) {
  return <section role="group" aria-label={label} aria-busy={busy || undefined} data-testid={testId}
    className={cn("my-1.5 w-full max-w-[520px] rounded-xl border bg-background px-4 py-3.5 text-sm",
      highlighted ? "border-primary/45" : "border-border", className)}>
    <header className="flex items-start gap-3">
      {icon && <CardTile tone={tone}>{icon}</CardTile>}
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <p className="font-semibold leading-snug text-foreground [overflow-wrap:anywhere]">{title}</p>
        {subtitle && <p className="text-[12.5px] leading-snug text-muted-foreground [overflow-wrap:anywhere]">{subtitle}</p>}
      </div>
      {trailing}
    </header>
    {children}
    {footer && <footer className="mt-3 flex flex-wrap items-center gap-2">{footer}</footer>}
  </section>
}
