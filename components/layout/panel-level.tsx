"use client"

import * as React from "react"
import type { LucideIcon } from "lucide-react"
import { ChevronLeft } from "lucide-react"

import { SecondaryPanelContext } from "@/components/layout/secondary-panel"
import { cn } from "@/lib/utils"

/**
 * Whether the keyboard's last stop was inside a secondary panel. A level change
 * unmounts the focused control (‹ Back, the row that opened the level) and focus
 * falls to <body>; this remembers that it had been in the panel, so the new
 * level can take it.
 */
let focusWasInPanel = false
let focusListening = false
function watchPanelFocus() {
  if (focusListening || typeof document === "undefined") return
  focusListening = true
  document.addEventListener("focusin", (e) => {
    const t = e.target as HTMLElement | null
    focusWasInPanel = !!t?.closest?.("[data-slot=secondary-panel],[data-slot=secondary-panel-sheet]")
  })
}

/**
 * The header of one level of a section's secondary panel (Harbor 4, rule 3):
 * the panel is a stack, each level one screen. "‹" goes up one level and the
 * level's own title sits beside it, in the same row, so the way back and the
 * place you are in read as one line ("‹ To handle 16", "‹ Scout 6").
 *
 * The section's root level has no parent: then the row is the section's icon
 * and name ("Inbox", "Chat") without the arrow, on desktop only (a phone's
 * top bar names the section already).
 *
 * One shape in every section (round 83, variant A): below the root the row
 * is "‹ [mark] Name  count" — the NAME of the place, never its code, in the
 * same sans semibold everywhere, cut with an ellipsis and whole in the
 * tooltip; callers pass plain text, not styled nodes.
 *
 * Icons are neutral (text colour, rule 5). A level that is an agent passes
 * its avatar as `leading`, the one place colour belongs.
 *
 * Esc is not bound here: a panel that wants Esc or Alt+← for "up" binds it
 * on its list (the chat list already does), so a field's Esc stays its own.
 */
export function PanelLevelHeader({
  parent,
  onBack,
  icon: Icon,
  leading,
  title,
  count,
  actions,
  className,
}: {
  /** The level above, for the arrow's accessible name ("Back to Inbox"). Omit at the root. */
  parent?: string
  onBack?: () => void
  icon?: LucideIcon
  /** Instead of `icon`: an avatar or a status mark. */
  leading?: React.ReactNode
  title: React.ReactNode
  /** How many rows the level lists, when that is worth saying. */
  count?: React.ReactNode
  /** A small tool at the end of the row (an icon button). */
  actions?: React.ReactNode
  className?: string
}) {
  const back = parent != null && onBack != null
  // A new level (entered from a row, or left with ‹) takes the keyboard focus on its heading
  // when focus was in the panel and the control that held it is gone.
  const heading = React.useRef<HTMLHeadingElement>(null)
  const levelKey = `${parent ?? ""}\u0000${typeof title === "string" ? title : ""}`
  React.useEffect(() => {
    watchPanelFocus()
  }, [])
  React.useLayoutEffect(() => {
    const active = document.activeElement
    if (focusWasInPanel && (!active || active === document.body)) heading.current?.focus({ preventScroll: true })
  }, [levelKey])
  return (
    <div
      data-slot="panel-level"
      data-root={back ? undefined : "true"}
      // A phone's top bar already names the section: the root row would repeat it.
      className={cn("flex h-12 shrink-0 items-center gap-1.5 border-b border-border px-2", !back && "max-md:hidden", className)}
    >
      {back && (
        <button
          type="button"
          onClick={onBack}
          aria-label={`Back to ${parent}`}
          title={`Back to ${parent}`}
          data-slot="panel-level-back"
          className="kit-tap grid size-7 shrink-0 place-items-center rounded-md border border-border bg-card text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]"
        >
          <ChevronLeft className="size-4" aria-hidden />
        </button>
      )}
      {leading ?? (Icon ? <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden /> : null)}
      <h2 ref={heading} tabIndex={-1} title={typeof title === "string" ? title : undefined} className="min-w-0 flex-1 truncate text-body font-semibold text-foreground focus:outline-none">{title}</h2>
      {count != null && count !== "" && (
        <span className="shrink-0 text-label tabular-nums text-muted-foreground" data-slot="panel-level-count">{count}</span>
      )}
      {actions}
    </div>
  )
}

/**
 * A level's header that also holds the secondary panel's collapse button, so
 * a level below the root has no empty toolbar row above it (Crews, Skills,
 * Vault). It claims the button from the panel while it is mounted.
 */
export function PanelLevelHeaderWithToggle(props: React.ComponentProps<typeof PanelLevelHeader>) {
  const panel = React.useContext(SecondaryPanelContext)
  const claim = panel?.claim
  React.useLayoutEffect(() => (claim ? claim() : undefined), [claim])
  return <PanelLevelHeader {...props} actions={<>{props.actions}{panel?.toggle}</>} />
}

/**
 * A short list under a quiet heading inside a panel level ("Needs you first 4",
 * "Working now 2"), with an optional "All ›" that opens the level holding the
 * whole list. The rows are the caller's.
 */
export function PanelShortList({
  label,
  count,
  onAll,
  allLabel = "All",
  children,
  className,
}: {
  label: string
  count?: number
  onAll?: () => void
  allLabel?: string
  children: React.ReactNode
  className?: string
}) {
  return (
    <section aria-label={label} data-slot="panel-short-list" className={cn("shrink-0 pt-2", className)}>
      <div className="flex items-center gap-1.5 px-3 pb-1">
        <span className="type-group-head text-muted-foreground-soft">{label}</span>
        {count != null && <span className="type-group-head tabular-nums text-muted-foreground-soft">{count}</span>}
        {onAll && (
          <button
            type="button"
            onClick={onAll}
            className="kit-tap ml-auto rounded px-1 text-label font-medium text-primary-hover hover:underline"
          >
            {allLabel} ›
          </button>
        )}
      </div>
      {children}
    </section>
  )
}
