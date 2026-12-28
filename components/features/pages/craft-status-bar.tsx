"use client"

import * as React from "react"
import { Info, MoreHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { HintTooltip } from "@/components/ui/hint-tooltip"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { cn } from "@/lib/utils"

/**
 * The state of a Craft document, as the one dot in the bar shows it. Colour is
 * on the dot only; the text and every control stay neutral.
 * - off: view only, nobody editing
 * - editing: you are editing or saving
 * - other: someone else (a person, an agent, another tab) edits, or a recovered copy waits
 * - proposal: an agent proposed changes
 * - error: not saved, a conflict, or the connection ended
 */
export type CraftStatusTone = "off" | "editing" | "other" | "proposal" | "error"

export interface CraftStatusAction {
  /** Stable key; the label when omitted. */
  key?: string
  label: string
  onClick(): void
  /** primary: the one filled action; outline and ghost for the rest. */
  variant?: "primary" | "outline" | "ghost"
  disabled?: boolean
  /** One sentence on hover and keyboard focus. */
  hint?: string
}

export type CraftStatusMenuItem =
  | { separator: true; key: string }
  | { separator?: false; key: string; label: string; detail?: string; onSelect?(): void; href?: string; disabled?: boolean }

export interface CraftStatusBarProps {
  tone: CraftStatusTone
  text: string
  /** Facts about the state, behind the ⓘ next to the text. */
  info?: React.ReactNode
  /** The accessible name of the ⓘ button. */
  infoLabel?: string
  /** A short live line after the text (a request sent, a countdown). */
  note?: React.ReactNode
  actions?: CraftStatusAction[]
  menu?: CraftStatusMenuItem[]
  /** The accessible name of the ⋯ button. */
  menuLabel?: string
  /** The toolbar's accessible name. */
  label?: string
  busy?: boolean
  /**
   * The state text is the page's status region (role="status"). Hosts that keep
   * their own screen-reader status (Sheet and Word) leave it off.
   */
  statusRole?: boolean
  /** Another live region of the page says this text: a screen reader hears it once. */
  saidElsewhere?: boolean
  className?: string
}

const DOT: Record<CraftStatusTone, string> = {
  off: "bg-muted-foreground/50",
  editing: "bg-success",
  other: "bg-warn",
  proposal: "bg-info",
  error: "bg-destructive",
}

const BUTTON_VARIANT = { primary: "default", outline: "outline", ghost: "ghost" } as const

/** One action of the bar, with its one-sentence hint when it has one. */
export function CraftStatusActionButton({ action }: { action: CraftStatusAction }) {
  const button = <Button type="button" size="sm" variant={BUTTON_VARIANT[action.variant ?? "outline"]} disabled={action.disabled} onClick={action.onClick}>{action.label}</Button>
  return action.hint ? <HintTooltip hint={action.hint}>{button}</HintTooltip> : button
}

/**
 * One quiet row above every Craft editor (Sheet, Word, PDF, CAD, FigCraft):
 * `[● dot] [state] [ⓘ] ……… [primary action] [second action] [⋯]`.
 * The hosts compute the state and pass the existing actions; this only lays them out.
 */
export function CraftStatusBar({ tone, text, info, infoLabel = "About this state", note, actions = [], menu = [], menuLabel = "More", label = "Document editing", busy = false, statusRole = false, saidElsewhere = false, className }: CraftStatusBarProps) {
  const items = menu.filter((item, index) => !item.separator || (index > 0 && index < menu.length - 1 && !menu[index - 1]?.separator))
  return <div role="toolbar" aria-label={label} aria-busy={busy} data-testid="craft-status-bar" data-tone={tone}
    className={cn("flex min-h-[40px] shrink-0 flex-wrap items-center gap-x-2 gap-y-1 border-b px-3 py-1 text-sm", className)}>
    <span aria-hidden data-slot="craft-status-dot" className={cn("size-2 shrink-0 rounded-full", DOT[tone])} />
    <span data-slot="craft-status-text" role={statusRole ? "status" : undefined} aria-live={saidElsewhere ? "off" : "polite"} className="min-w-0 truncate">{text}</span>
    {info && <Popover>
      <PopoverTrigger asChild>
        <Button type="button" variant="ghost" size="icon-xs" aria-label={infoLabel} className="shrink-0 text-muted-foreground"><Info aria-hidden /></Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="max-w-xs text-sm">{info}</PopoverContent>
    </Popover>}
    {note && <span className="min-w-0 whitespace-normal break-words text-xs text-muted-foreground">{note}</span>}
    <span className="ml-auto flex shrink-0 flex-wrap items-center gap-1.5">
      {actions.map(action => <CraftStatusActionButton key={action.key ?? action.label} action={action} />)}
      {items.length > 0 && <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button type="button" variant="ghost" size="icon-sm" aria-label={menuLabel}><MoreHorizontal className="size-4" aria-hidden /></Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="max-w-xs">
          {items.map(item => item.separator
            ? <DropdownMenuSeparator key={item.key} />
            : item.href
              ? <DropdownMenuItem key={item.key} disabled={item.disabled} asChild><a href={item.href} target="_blank" rel="noopener noreferrer">{item.label}</a></DropdownMenuItem>
              : <DropdownMenuItem key={item.key} disabled={item.disabled} onSelect={() => item.onSelect?.()}>
                <span>{item.label}{item.detail && <small className="block text-muted-foreground">{item.detail}</small>}</span>
              </DropdownMenuItem>)}
        </DropdownMenuContent>
      </DropdownMenu>}
    </span>
  </div>
}
