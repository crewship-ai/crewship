"use client"

import * as React from "react"
import { createPortal } from "react-dom"
import type { LucideIcon } from "lucide-react"
import { cn } from "@/lib/utils"
import type { AgentMode, FrameAction, FrameLayout, SlotName } from "./types"

/** A drawer section a body mounted: a tab, or an agent mode's form (hidden from the tab row). */
export interface SectionMeta {
  id: string
  label: string
  icon?: LucideIcon
  /** Sort key among the kind's own tabs; common tabs keep their fixed order. */
  order?: number
  hidden?: boolean
}

export type HeaderPlace = "version" | "tools"
/**
 * How much the header row can hold beside the name, which comes first.
 * `full`: every control. `short`: Edit, the version, the menu and Share; the
 * rest is in the menu. `least` (always on a phone): the menu and Share.
 */
export type HeaderRoom = "full" | "short" | "least"
/** What a body adds to the header's one menu. `history`: its version control opens History. `comments`: its own Comment tool opens Comments. */
export interface HeaderMenu { actions: FrameAction[]; history?: boolean; comments?: boolean }

interface FrameContextValue {
  layout: FrameLayout
  headerRoom: HeaderRoom
  slotLayer: HTMLElement | null
  /** The phone's top row: view on the left, output on the right (see SLOT_POSITION). */
  topDock: { view: HTMLElement | null; output: HTMLElement | null }
  /** The header row's places for a body: the version beside the status, and its own tools before the menu. */
  headerDock: Record<HeaderPlace, HTMLElement | null>
  registerMenu: (id: string, menu: HeaderMenu | null) => void
  sections: ReadonlyMap<string, SectionMeta>
  register: (meta: SectionMeta) => () => void
  target: (id: string) => HTMLElement | null
  /** Opens the drawer on a tab, or closes it with null. */
  openDrawer: (tab: string | null) => void
  drawerTab: string | null
  /** Opens the Share dialog of the header; missing when this person may not share. */
  share?: () => void
}

export const FrameContext = React.createContext<FrameContextValue | null>(null)

/** The open artifact's frame, for a body that needs its layout or drawer. Null outside a frame. */
export function useArtifactFrame(): Pick<FrameContextValue, "layout" | "headerRoom" | "openDrawer" | "drawerTab" | "share"> | null {
  const frame = React.useContext(FrameContext)
  return frame ? { layout: frame.layout, headerRoom: frame.headerRoom, openDrawer: frame.openDrawer, drawerTab: frame.drawerTab, share: frame.share } : null
}

/** A body's control in the frame's one header row. A narrow row has no room for it (`headerRoom`): offer the same through `useFrameMenu`. */
export function ArtifactHeader({ place, children }: { place: HeaderPlace; children: React.ReactNode }) {
  const host = React.useContext(FrameContext)?.headerDock[place]
  return host ? createPortal(children, host) : null
}

/** Adds a body's entries to the header's "…" menu while it is mounted. Entries always run their latest handler. */
export function useFrameMenu(id: string, actions: FrameAction[], options: { history?: boolean; comments?: boolean } = {}) {
  const register = React.useContext(FrameContext)?.registerMenu
  const latest = React.useRef(actions)
  React.useLayoutEffect(() => { latest.current = actions })
  const { history = false, comments = false } = options
  // Icons and handlers are compared by what the menu shows, so a render with the same entries registers nothing.
  const key = JSON.stringify(actions, (name, value) => name === "icon" ? undefined : value)
  React.useEffect(() => {
    if (!register) return
    const run = (path: number[]) => () => path.reduce<FrameAction | undefined>((at, index, depth) => depth ? at?.items?.[index] : latest.current[index], undefined)?.onSelect?.()
    const bind = (list: FrameAction[], path: number[]): FrameAction[] => list.map((action, index) => ({ ...action, onSelect: run([...path, index]), ...(action.items ? { items: bind(action.items, [...path, index]) } : {}) }))
    register(id, { actions: bind(latest.current, []), history, comments })
  }, [register, id, key, history, comments])
  React.useEffect(() => () => register?.(id, null), [register, id])
}

/**
 * Where each slot floats over the stage. Desktop and tablet follow
 * `ART.slot`. On a phone, view and output share one top row (the frame's
 * dock): view fills it and scrolls sideways, output keeps the top-right
 * corner. Every body already leaves that band free, so output never floats
 * over the reading area. Tools are a bottom bar with nav above it, viewport
 * is hidden, panel is a bottom sheet.
 */
export const SLOT_POSITION: Record<SlotName, { wide: string; phone: string }> = {
  view: { wide: "left-3 top-3", phone: "min-w-0 flex-1 overflow-x-auto whitespace-nowrap [scrollbar-width:none] [&>*]:shrink-0" },
  output: { wide: "right-3 top-3", phone: "shrink-0" },
  tools: { wide: "bottom-3 left-1/2 -translate-x-1/2 max-w-[calc(100%-1.5rem)] overflow-x-auto [scrollbar-width:none]", phone: "inset-x-2 bottom-2 justify-start overflow-x-auto [scrollbar-width:none] [&>*]:shrink-0" },
  viewport: { wide: "right-3 bottom-3", phone: "hidden" },
  nav: { wide: "left-3 bottom-3", phone: "left-2 bottom-[3.75rem]" },
  panel: { wide: "left-3 top-16 bottom-16 w-[244px] flex-col items-stretch p-0", phone: "inset-x-0 bottom-0 h-[62%] flex-col items-stretch rounded-b-none rounded-t-xl p-0 z-20" },
}

/**
 * A floating control group inside the content, in the same place for the
 * same purpose in every kind:
 *   view     what am I looking at (mode, page, version)        top left
 *   output   present, play, run, export, refresh                top right
 *   tools    create and edit, ONLY while editing                bottom centre
 *   viewport zoom, fit, device width, counts                    bottom right
 *   nav      move through content (filmstrip, sheets, n / N)    bottom left
 *   panel    optional navigator (layers, outline)               left edge
 * Menus inside a slot must portal (components/ui DropdownMenu, Popover):
 * the phone view row scrolls and would clip an inline menu.
 */
export function ArtifactSlot({ name, label, className, children }: { name: SlotName; label?: string; className?: string; children: React.ReactNode }) {
  const frame = React.useContext(FrameContext)
  if (!frame?.slotLayer) return null
  const phone = frame.layout === "phone"
  const docked = phone && (name === "view" || name === "output")
  const host = docked ? frame.topDock[name as "view" | "output"] : frame.slotLayer
  if (!host) return null
  const position = SLOT_POSITION[name][phone ? "phone" : "wide"]
  return createPortal(
    <div role={name === "tools" || name === "view" || name === "nav" ? "toolbar" : "group"} aria-label={label ?? name}
      data-artifact-slot={name} data-layout={frame.layout}
      // A press on a tool must not take focus from what is being edited (#5155 D01). On a phone, the
      // emulated mousedown after a touch moved focus to the button, the keyboard state ended, the tab bar
      // came back and the bar moved before the click landed: the first tap did nothing. Keyboard focus is unchanged.
      onMouseDown={name === "tools" ? event => { if ((event.target as Element).closest("button")) event.preventDefault() } : undefined}
      className={cn("pointer-events-auto z-10 flex items-center gap-0.5 rounded-lg border border-border/60 bg-card/95 p-[3px] shadow-md backdrop-blur", docked ? "relative" : "absolute", position, className)}>
      {children}
    </div>,
    host,
  )
}

/**
 * An icon control for a slot (30 px, 44 px on touch). `on` may be "mixed"
 * (a toggle that applies to part of the selection), shown with a dashed
 * outline and announced as partly pressed. `shortcut` is shown in the
 * tooltip and exposed as `aria-keyshortcuts`.
 */
export const ArtifactTool = React.forwardRef<HTMLButtonElement, React.ButtonHTMLAttributes<HTMLButtonElement> & { icon: LucideIcon; label: string; on?: boolean | "mixed"; text?: React.ReactNode; shortcut?: string }>(
  function ArtifactTool({ icon: Icon, label, on, text, shortcut, className, children, ...props }, ref) {
    return <button ref={ref} type="button" aria-label={label} title={shortcut ? `${label} (${shortcut.replace("Mod", isApple() ? "⌘" : "Ctrl")})` : label} aria-pressed={on}
      aria-keyshortcuts={shortcut?.replace("Mod", isApple() ? "Meta" : "Control")} {...props}
      className={cn("relative inline-flex h-[30px] min-w-[30px] items-center justify-center gap-1.5 rounded-[var(--radius-row)] px-[7px] text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-40 coarse:min-h-[44px] coarse:min-w-[44px]",
        on === true && "bg-primary/12 text-primary-hover", on === "mixed" && "text-primary-hover outline outline-1 -outline-offset-2 outline-dashed outline-primary/50", className)}>
      <Icon aria-hidden className="size-4" />{text && <span>{text}</span>}{children}
    </button>
  })

const isApple = () => typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)

export const ArtifactToolSeparator = () => <span aria-hidden className="mx-[3px] h-[18px] w-px shrink-0 bg-border" />

function useSection(meta: SectionMeta) {
  const frame = React.useContext(FrameContext)
  const register = frame?.register
  const { id, label, icon, order, hidden } = meta
  React.useEffect(() => register?.({ id, label, icon, order, hidden }), [register, id, label, icon, order, hidden])
  return frame?.target(id) ?? null
}

/**
 * Content for one drawer tab, from the body that owns its data. Mounting it
 * is what makes the tab (and its header button) appear; unmounting removes
 * it. `tab` is "comments", "history", "info" or a kind tab id. The content
 * stays mounted while the drawer is closed, so its state survives.
 */
export function ArtifactDrawerSection({ tab, label, icon, order, children }: { tab: string; label: string; icon?: LucideIcon; order?: number; children: React.ReactNode }) {
  const target = useSection({ id: tab, label, icon, order })
  return target ? createPortal(children, target) : null
}

/** An agent mode the kind sends through its own existing form (Craft task, comment queue). Mounted only while the backend admits it. */
export function ArtifactAgentMode({ mode, children }: { mode: Exclude<AgentMode, "ask">; children: React.ReactNode }) {
  const target = useSection({ id: `agent:${mode}`, label: mode, hidden: true })
  return target ? createPortal(children, target) : null
}

/** One sentence under the agent modes, for what this artifact's agents can't do from here. It adds no mode of its own. */
export function ArtifactAgentNote({ children }: { children: React.ReactNode }) {
  const target = useSection({ id: "agent:note", label: "note", hidden: true })
  return target ? createPortal(children, target) : null
}
