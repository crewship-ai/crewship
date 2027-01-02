"use client"

import { useEffect, useRef, useState } from "react"
import dynamic from "next/dynamic"
import {
  Activity, CalendarClock, ChevronDown, ChevronUp,
  Files, GitCompareArrows, MessageCircle, Play, ScrollText,
  Terminal, Workflow,
} from "lucide-react"
import { cn } from "@/lib/utils"

import { useUserPreference } from "@/hooks/use-user-preference"
import { useAbilities } from "@/hooks/use-abilities"

import type { BottomPanelProps, BottomTab } from "./types"
import { PanelEmptyText } from "./shared"
import { ExecTab } from "./exec-tab"
import { FilesTab } from "./files-tab"
import { leaveFileEdits } from "@/components/features/chat/files/file-edits"
import { ActivityTab } from "./activity-tab"
import { RunsTab } from "./runs-tab"
import { CommentsTab } from "./comments-tab"
import { ChangesTab } from "./changes-tab"
import { ScheduleTab } from "./schedule-tab"
import { LogsTab } from "./logs-tab"
import { TraceTab } from "./trace-tab"

export type { BottomTab, BottomPanelProps } from "./types"

// Terminal tab is heavy (xterm.js + addons + CSS) — load only when the
// user opens the tab, not eagerly on canvas mount. ssr:false because
// xterm needs the real DOM.
const BottomPanelTerminal = dynamic(
  () => import("@/components/features/crews/bottom-panel-terminal").then((m) => m.BottomPanelTerminal),
  {
    ssr: false,
    loading: () => (
      <div className="h-full grid place-items-center text-xs text-muted-foreground">
        Loading terminal…
      </div>
    ),
  },
)

// Registry of every tab the dock can render. A page selects which subset
// to show via BottomPanelProps.tabs; the entries here are the single source
// of truth for label + icon so all pages stay visually consistent.
type TabMeta = { label: string; icon: typeof Terminal }
const TAB_META: Record<BottomTab, TabMeta> = {
  // crew / agent
  exec: { label: "Logs", icon: ScrollText },
  files: { label: "Files", icon: Files },
  terminal: { label: "Terminal", icon: Terminal },
  // issue / mission
  activity: { label: "Activity", icon: Activity },
  runs: { label: "Runs", icon: Play },
  changes: { label: "Changes", icon: GitCompareArrows },
  comments: { label: "Comments", icon: MessageCircle },
  // routine
  schedule: { label: "Schedule", icon: CalendarClock },
  // run / activity
  logs: { label: "Logs", icon: ScrollText },
  trace: { label: "Trace", icon: Workflow },
}

// Default tab set: the crew container's Terminal and Files (Harbor 2). The
// agent's run log (exec) is added by the Crews page for an agent.
const DEFAULT_TABS: BottomTab[] = ["terminal", "files"]

// Sensible bounds for the resize gesture. The min keeps something
// useful visible (headers + a few rows); the max stops the panel
// from eating the whole viewport on a tall monitor. 320 is the same
// default the panel used before being resizable.
const PANEL_HEIGHT_MIN = 160
const PANEL_HEIGHT_MAX = 900
const PANEL_HEIGHT_DEFAULT = 320

/**
 * Collapsible bottom panel matching /orchestration's drawer pattern.
 * Crews shows Terminal and Files (and an agent's Logs); other pages pass their own set.
 * Default: collapsed (36 px). Click any tab → expand to 320 px.
 *
 * Tab content is selection-aware: agent-scoped when an agent is
 * selected, crew-scoped when a crew is selected, workspace-wide
 * otherwise. Each tab lives in its own file under ./*-tab.tsx — this
 * component is the chrome (tab strip, resize handle, expand toggle)
 * + the router that picks which tab to render.
 */
export function BottomPanel({
  workspaceId,
  context,
  tabs,
  initialTab,
  initialOpen = false,
  onOpenChange,
  request = null,
}: BottomPanelProps) {
  const { role } = useAbilities()
  const tabIds = tabs && tabs.length > 0 ? tabs : DEFAULT_TABS
  // Fall back to the first tab in the page's own set rather than a hardcoded
  // "messages" (which a non-crew page may not even show).
  const firstTab = initialTab && tabIds.includes(initialTab) ? initialTab : tabIds[0]
  const [tab, setTab] = useState<BottomTab>(firstTab)
  const [open, setOpen] = useState(initialOpen)
  const [fileDirty, setFileDirty] = useState(false)
  const [height, setHeight] = useUserPreference<number>(
    "crews.bottomPanel.height",
    PANEL_HEIGHT_DEFAULT,
  )
  const dragRef = useRef<{ startY: number; startH: number } | null>(null)
  const [dragging, setDragging] = useState(false)

  /**
   * The stored height is a synced user preference, so one chosen on a desktop
   * — up to PANEL_HEIGHT_MAX — arrives on a phone taller than the viewport,
   * and since the canvas beside it is the only `min-h-0` sibling the canvas
   * collapses to nothing rather than the panel yielding.
   *
   * Clamped here rather than in the style, so the drag, the rendered height
   * and the value the resize slider announces are all the same number. A
   * clamp applied only when rendering left the gesture with a dead zone in
   * both directions once it passed the ceiling.
   */
  const [viewportH, setViewportH] = useState<number | null>(null)
  useEffect(() => {
    const read = () => setViewportH(window.innerHeight)
    read()
    window.addEventListener("resize", read)
    return () => window.removeEventListener("resize", read)
  }, [])
  const ceiling = Math.max(
    PANEL_HEIGHT_MIN,
    viewportH ? Math.round(viewportH * 0.6) : PANEL_HEIGHT_MAX,
  )
  const clampedHeight = Math.min(height, ceiling)

  // The page can ask for another tab or state, as when a phone is turned and
  // its width becomes a desktop's. Not over a file with unsaved text.
  const unsaved = fileDirty && open && tab === "files"
  // eslint-disable-next-line react-hooks/exhaustive-deps -- only when the page asks, not once the text is saved
  useEffect(() => { if (!unsaved) setTab(firstTab) }, [firstTab])
  // eslint-disable-next-line react-hooks/exhaustive-deps -- as above
  useEffect(() => { if (!unsaved) setOpen(initialOpen) }, [initialOpen])

  useEffect(() => { onOpenChange?.(open) }, [open, onOpenChange])

  // Another tab and collapsing both take the Files editor away.
  const leaveFiles = (go: () => void) => leaveFileEdits(unsaved, () => { setFileDirty(false); go() })
  const showTab = (next: BottomTab) => {
    if (next === tab && open) return
    leaveFiles(() => { setTab(next); setOpen(true) })
  }

  // "Terminal" in the top bar: open on that tab; a new `at` opens it again.
  useEffect(() => {
    if (!request || !tabIds.includes(request.tab)) return
    showTab(request.tab)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- keyed on the request
  }, [request?.at])

  // Mouse-driven resize. We track on document so the gesture survives
  // even if the cursor leaves the handle hitbox (typical desktop drag
  // behaviour). Touchstart hooks the same flow so tablets get it too.
  useEffect(() => {
    if (!dragging) return
    const onMove = (clientY: number) => {
      if (!dragRef.current) return
      const delta = dragRef.current.startY - clientY
      const next = Math.min(
        ceiling,
        Math.max(PANEL_HEIGHT_MIN, dragRef.current.startH + delta),
      )
      setHeight(next)
    }
    const onMouseMove = (e: MouseEvent) => onMove(e.clientY)
    const onTouchMove = (e: TouchEvent) => {
      if (e.touches.length > 0) onMove(e.touches[0].clientY)
    }
    const onUp = () => {
      dragRef.current = null
      setDragging(false)
      document.body.style.userSelect = ""
      document.body.style.cursor = ""
    }
    document.addEventListener("mousemove", onMouseMove)
    document.addEventListener("mouseup", onUp)
    document.addEventListener("touchmove", onTouchMove, { passive: true })
    document.addEventListener("touchend", onUp)
    return () => {
      document.removeEventListener("mousemove", onMouseMove)
      document.removeEventListener("mouseup", onUp)
      document.removeEventListener("touchmove", onTouchMove)
      document.removeEventListener("touchend", onUp)
    }
  }, [dragging, setHeight, ceiling])

  const startDrag = (clientY: number) => {
    if (!open) return
    // Start from what is on screen, not from the stored preference: they
    // differ whenever a desktop-sized height meets a phone ceiling.
    dragRef.current = { startY: clientY, startH: clampedHeight }
    setDragging(true)
    document.body.style.userSelect = "none"
    document.body.style.cursor = "ns-resize"
  }

  return (
    <div
      className={cn(
        "shrink-0 border-t border-foreground/8 bg-card flex flex-col relative",
        // Disable height transitions during a drag so the gesture
        // tracks the cursor 1:1 instead of lerping behind it.
        !dragging && "transition-[height] duration-200",
      )}
      style={{ height: open ? `${clampedHeight}px` : "36px" }}
    >
      {/* Resize handle — sits at the very top edge, hovers a thin grab
          target. Pointer-events only when the panel is open (it'd be
          confusing to drag a collapsed strip). */}
      {open && (
        <div
          role="separator"
          aria-orientation="horizontal"
          aria-label="Resize bottom panel"
          aria-valuenow={clampedHeight}
          aria-valuemin={PANEL_HEIGHT_MIN}
          aria-valuemax={ceiling}
          tabIndex={0}
          onMouseDown={(e) => {
            e.preventDefault()
            startDrag(e.clientY)
          }}
          onTouchStart={(e) => {
            if (e.touches.length > 0) startDrag(e.touches[0].clientY)
          }}
          onKeyDown={(e) => {
            // Keyboard nudge for accessibility — 16 px steps with
            // arrow keys, 64 px with PageUp/Down.
            const step = e.key === "PageUp" || e.key === "PageDown" ? 64 : 16
            if (e.key === "ArrowUp" || e.key === "PageUp") {
              e.preventDefault()
              // From the rendered height, to the same ceiling as the drag:
              // stepping from a stored desktop height on a phone changed the
              // preference and nothing on screen.
              setHeight(Math.min(ceiling, clampedHeight + step))
            } else if (e.key === "ArrowDown" || e.key === "PageDown") {
              e.preventDefault()
              setHeight(Math.max(PANEL_HEIGHT_MIN, clampedHeight - step))
            }
          }}
          className={cn(
            "absolute -top-[3px] left-0 right-0 h-[6px] z-10 cursor-ns-resize",
            "before:absolute before:inset-x-0 before:top-[2px] before:h-[2px] before:transition-colors",
            dragging
              ? "before:bg-primary/50"
              : "before:bg-transparent hover:before:bg-primary/30",
          )}
        />
      )}

      {/* The tablist holds tabs and nothing else. The collapse control used to
          sit inside it, which axe reports as `aria-required-children`
          (critical): a `tablist` may only contain `tab` children, so a plain
          button in there makes the whole group ambiguous to a screen reader —
          it is announced as a tab set containing something that is not a tab.
          The strip is now a plain flex row with the tablist and the control as
          siblings; nothing moves visually. */}
      <div className="h-9 shrink-0 flex items-center gap-1 px-2 text-xs">
        <div role="tablist" aria-label="Bottom panel" className="flex min-w-0 items-center gap-1 overflow-x-auto">
          {tabIds.map((id) => {
          const meta = TAB_META[id]
          const Icon = meta.icon
          const active = tab === id && open
          return (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => showTab(id)}
              className={cn(
                "px-2.5 py-1 rounded flex items-center gap-1.5 transition-colors whitespace-nowrap",
                active && "bg-foreground/[0.06] text-foreground",
                !active && "text-muted-foreground hover:bg-foreground/5",
              )}
            >
              <Icon className="h-3 w-3" />
              {meta.label}
            </button>
          )
        })}
        </div>
        <div className="ml-auto flex items-center gap-2">
          <button
            type="button"
            onClick={() => leaveFiles(() => setOpen(!open))}
            className="p-1 rounded hover:bg-foreground/5 text-muted-foreground"
            aria-label={open ? "Collapse bottom panel" : "Expand bottom panel"}
            aria-expanded={open}
            title={open ? "Collapse" : "Expand"}
          >
            {open ? <ChevronDown className="h-3 w-3" /> : <ChevronUp className="h-3 w-3" />}
          </button>
        </div>
      </div>

      {open && (
        <div role="tabpanel" aria-label={`${TAB_META[tab].label} panel`} className="flex-1 min-h-0 overflow-hidden border-t border-foreground/5">
          {tab === "exec" && <ExecTab workspaceId={workspaceId} context={context} />}
          {tab === "files" && (context === null || context.kind === "agent" || context.kind === "crew") && (
            <FilesTab workspaceId={workspaceId} context={context} onDirtyChange={setFileDirty} />
          )}
          {tab === "activity" && <ActivityTab workspaceId={workspaceId} context={context} />}
          {tab === "runs" && <RunsTab workspaceId={workspaceId} context={context} />}
          {tab === "changes" && <ChangesTab workspaceId={workspaceId} context={context} />}
          {tab === "comments" && <CommentsTab workspaceId={workspaceId} context={context} />}
          {tab === "schedule" && <ScheduleTab workspaceId={workspaceId} context={context} />}
          {tab === "logs" && <LogsTab workspaceId={workspaceId} context={context} />}
          {tab === "trace" && <TraceTab workspaceId={workspaceId} context={context} />}
          {tab === "terminal" && (
            role === "VIEWER" ? (
              <PanelEmptyText>Viewers cannot open a shell in a crew container. A member or a manager can.</PanelEmptyText>
            ) : context?.kind === "agent" && context.crewId && context.crewSlug ? (
              <BottomPanelTerminal
                key={`agent:${context.agentSlug}`}
                agentName={context.agentName}
                agentSlug={context.agentSlug}
                crewId={context.crewId}
                crewSlug={context.crewSlug}
              />
            ) : context?.kind === "crew" ? (
              // The crew's own shell: no agent, the server starts it in /crew/shared.
              <BottomPanelTerminal key={`crew:${context.crewSlug}`} agentName={context.crewSlug} crewId={context.crewId} crewSlug={context.crewSlug} />
            ) : (
              <PanelEmptyText>
                {context?.kind === "agent"
                  ? "This agent has no crew, so it has no container to open a shell in."
                  : "Open a crew or an agent to open a shell."}
              </PanelEmptyText>
            )
          )}
        </div>
      )}
    </div>
  )
}
