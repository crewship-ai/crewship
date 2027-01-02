"use client"

import * as React from "react"
import type { LucideIcon } from "lucide-react"
import { Check, Clock, Hand, Info, Play, Plus, User, X } from "lucide-react"
import { Popover, PopoverAnchor, PopoverContent } from "@/components/ui/popover"
import { QuietList, QuietRow, type QuietTone } from "@/components/layout/quiet-row"
import { addDays, dateKey } from "@/lib/routine-calendar"
import {
  CELL_CAP,
  agendaLayout,
  agentLanes,
  dayLabel,
  monthLayout,
  nowLineAfter,
  weekLayout,
  type CalendarItem,
  type CalendarItemStatus,
  type CalendarScope,
} from "@/lib/calendar/model"
import { cn } from "@/lib/utils"

// Week, Agenda and Month (CAL-WEEK / CAL-AGENDA / CAL-MONTH). Harbor 4: an
// item is neutral; only its state has colour (the icon on a grid, the dot in
// the agenda), never colour alone. A picked item opens in place: a popover on
// its chip in the grids, the detail under its row in the agenda.

export const STATUS_ICON: Record<CalendarItemStatus, { icon: LucideIcon; className: string; label: string }> = {
  ok: { icon: Check, className: "text-success", label: "Done" },
  wait: { icon: Hand, className: "text-warn", label: "Waiting for someone" },
  bad: { icon: X, className: "text-destructive", label: "Could not finish" },
  plan: { icon: Clock, className: "text-primary", label: "Planned" },
  run: { icon: Play, className: "text-primary", label: "Running" },
  info: { icon: Info, className: "text-muted-foreground", label: "Stopped" },
}

/** The agenda row's dot: the state, the row's only colour. */
export const STATUS_TONE: Record<CalendarItemStatus, QuietTone> = {
  ok: "good",
  wait: "attention",
  bad: "bad",
  plan: "neutral",
  run: "running",
  info: "neutral",
}

/** The detail of a picked item, drawn by the page (it owns the actions and their dialogs). */
export type CalendarDetail = (item: CalendarItem) => React.ReactNode

/** The first `cap` items of a cell, plus the picked one when it sits beyond them, so its popover has a place. */
const capWith = (list: CalendarItem[], cap: number, selectedId: string | null) => {
  const shown = list.slice(0, cap)
  const picked = selectedId ? list.find((i) => i.id === selectedId) : undefined
  return picked && !shown.includes(picked) ? [...shown, picked] : shown
}

function StatusIcon({ status, className }: { status: CalendarItemStatus; className?: string }) {
  const s = STATUS_ICON[status]
  const Icon = s.icon
  return <Icon aria-label={s.label} role="img" className={cn("size-3 shrink-0", s.className, className)} />
}

const weekdays = Array.from({ length: 7 }, (_, i) => new Date(2026, 0, 5 + i).toLocaleDateString("en-GB", { weekday: "short" }))

/** One item in a week cell or a month day: time, state icon, name; picked, its detail in a popover. */
function ItemChip({
  item,
  selected,
  onPick,
  detail,
  compact = false,
}: {
  item: CalendarItem
  selected: boolean
  onPick: (id: string | null) => void
  detail?: CalendarDetail
  compact?: boolean
}) {
  const chipRef = React.useRef<HTMLButtonElement>(null)
  const outside = React.useRef(false)
  const chip = (
    <button
      ref={chipRef}
      type="button"
      data-calendar-item={item.id}
      aria-pressed={selected}
      aria-haspopup={detail ? "dialog" : undefined}
      onClick={(e) => {
        e.stopPropagation()
        onPick(selected ? null : item.id)
      }}
      title={`${item.title} · ${item.subtitle}`}
      className={cn(
        "kit-tap flex w-full min-w-0 items-center gap-1 rounded-md text-left text-label transition-colors",
        compact ? "px-1.5 py-px" : "px-1.5 py-1",
        item.status === "plan" ? "bg-card ring-1 ring-inset ring-border" : "bg-muted",
        item.status === "bad" && "ring-1 ring-inset ring-destructive/50",
        "hover:bg-foreground/[0.06]",
        selected && "outline outline-2 outline-offset-1 outline-primary",
      )}
    >
      {item.time && <span className="shrink-0 font-mono text-micro text-muted-foreground">{item.time}</span>}
      <StatusIcon status={item.status} />
      <span className="min-w-0 truncate font-medium">{item.title}</span>
    </button>
  )
  if (!detail) return chip
  return (
    <Popover open={selected} onOpenChange={(open) => !open && onPick(null)}>
      <PopoverAnchor asChild>{chip}</PopoverAnchor>
      <PopoverContent
        align="start"
        className="w-80 p-3"
        aria-label={item.title}
        data-testid="calendar-item-popover"
        // A click on another chip picks that one; the popover must not swallow it as "outside".
        onOpenAutoFocus={() => {
          outside.current = false
        }}
        onInteractOutside={(e) => {
          const t = e.target as HTMLElement | null
          if (t?.closest?.("[data-calendar-item]")) e.preventDefault()
          else outside.current = true
        }}
        // Closed with Esc (or J/K), focus goes back to the chip, not to the page body.
        onCloseAutoFocus={(e) => {
          e.preventDefault()
          if (!outside.current) chipRef.current?.focus()
        }}
      >
        {detail(item)}
      </PopoverContent>
    </Popover>
  )
}

const dayHead = (d: Date, todayKey: string) => {
  const key = dateKey(d)
  return (
    <span className={cn("flex items-baseline justify-center gap-1.5 px-1 py-2 text-label", key < todayKey && "opacity-70")}>
      <small className="text-muted-foreground">{d.toLocaleDateString("en-GB", { weekday: "short" })}</small>
      <b className={cn("font-semibold", key === todayKey && "rounded-full bg-primary px-1.5 text-primary-foreground")}>{d.getDate()}</b>
    </span>
  )
}

/** Week: an All day row (date-only items), then only the hours that have something; a "now" line this week. */
export function CalendarWeek({
  items,
  from,
  selectedId,
  onPick,
  onOpenDay,
  onPlan,
  detail,
  now = new Date(),
}: {
  items: CalendarItem[]
  from: Date
  selectedId: string | null
  onPick: (id: string | null) => void
  detail?: CalendarDetail
  /** "+N" in a cell: the day's agenda. */
  onOpenDay: (key: string) => void
  /** A click on an empty part of a cell plans a start there (absent without the right). */
  onPlan?: (at: Date) => void
  now?: Date
}) {
  const { days, allDay, timed, times } = weekLayout(items, from)
  const todayKey = dateKey(now)
  const thisWeek = days.some((d) => dateKey(d) === todayKey)
  const nowAfter = thisWeek ? nowLineAfter(times, now) : null
  const todayCol = days.findIndex((d) => dateKey(d) === todayKey)
  const GRID = "grid grid-cols-[56px_repeat(7,minmax(0,1fr))]"
  const cell = (list: CalendarItem[], day: Date, time: string | null) => {
    const key = dateKey(day)
    const shown = capWith(list, CELL_CAP, selectedId)
    const more = list.length - shown.length
    return (
      <div
        key={key}
        data-testid={time == null ? `week-allday-${key}` : `week-cell-${key}-${time}`}
        className={cn("group relative flex min-h-11 min-w-0 flex-col gap-1 border-l border-border p-1", key === todayKey && "bg-primary/[0.04]")}
      >
        {shown.map((i) => (
          <ItemChip key={i.id} item={i} selected={selectedId === i.id} onPick={onPick} detail={detail} />
        ))}
        {more > 0 && (
          <button type="button" onClick={() => onOpenDay(key)} className="kit-tap self-start rounded px-1 text-micro text-muted-foreground hover:text-foreground">
            +{more}
          </button>
        )}
        {onPlan && time != null && (
          <button
            type="button"
            aria-label={`Schedule a start on ${day.toLocaleDateString("en-GB", { weekday: "short", day: "numeric", month: "short" })} at ${time}`}
            onClick={() => onPlan(new Date(day.getFullYear(), day.getMonth(), day.getDate(), Number(time.slice(0, 2)), Number(time.slice(3, 5))))}
            className="kit-tap mt-auto grid min-h-6 place-items-center rounded-md border border-dashed border-border text-muted-foreground opacity-0 transition-opacity focus-visible:opacity-100 group-hover:opacity-100 coarse:hidden"
          >
            <Plus className="size-3" aria-hidden />
          </button>
        )}
      </div>
    )
  }
  const nowLine = (
    <div key="now" className={cn(GRID, "relative h-0")} aria-hidden data-testid="week-now">
      <span className="absolute -top-2 left-1 bg-card px-0.5 font-mono text-micro text-destructive">
        {now.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })}
      </span>
      <i className="relative -top-px h-0.5 bg-destructive" style={{ gridColumn: `${todayCol + 2}` }} />
    </div>
  )
  return (
    <div className="space-y-2">
      <div className="overflow-x-auto rounded-xl border border-border bg-card" role="grid" aria-label="Week">
        <div className="min-w-[760px]">
          <div className={cn(GRID, "border-b border-border bg-muted/40")} role="row">
            <span />
            {days.map((d) => (
              <span key={dateKey(d)} role="columnheader">
                {dayHead(d, todayKey)}
              </span>
            ))}
          </div>
          {allDay.length > 0 && (
            <div className={cn(GRID, "border-b border-border bg-muted/40")} role="row">
              <span className="px-1.5 py-2 text-right font-mono text-micro text-muted-foreground">All day</span>
              {days.map((d) => cell(allDay.filter((i) => i.day === dateKey(d)), d, null))}
            </div>
          )}
          {nowAfter === -1 && nowLine}
          {times.map((t, idx) => (
            <div key={t} role="row">
              <div className={cn(GRID, "border-b border-border")}>
                <span data-hour-label className="px-1.5 py-2 text-right font-mono text-micro text-muted-foreground">{t}</span>
                {days.map((d) => cell(timed.filter((i) => i.day === dateKey(d) && i.time === t), d, t))}
              </div>
              {nowAfter === idx && nowLine}
            </div>
          ))}
          {!times.length && !allDay.length && (
            <p className="px-4 py-6 text-center text-body text-muted-foreground">Nothing this week.</p>
          )}
        </div>
      </div>
      <p className="text-label text-muted-foreground">Only times with something in them are shown.</p>
    </div>
  )
}

/** Agents: one row per agent, what it has to run this week; dates nobody works on sit at the bottom. */
export function CalendarLanes({
  items,
  from,
  selectedId,
  onPick,
  detail,
  now = new Date(),
}: {
  items: CalendarItem[]
  from: Date
  selectedId: string | null
  onPick: (id: string | null) => void
  detail?: CalendarDetail
  now?: Date
}) {
  const { days, lanes, none } = agentLanes(items, from)
  const todayKey = dateKey(now)
  const GRID = "grid grid-cols-[140px_repeat(7,minmax(0,1fr))]"
  const dayCell = (list: CalendarItem[], day: Date, laneKey: string) => {
    const key = dateKey(day)
    const shown = capWith(list, CELL_CAP, selectedId)
    return (
      <div key={key} data-testid={`lane-cell-${laneKey}-${key}`} className={cn("flex min-h-11 min-w-0 flex-col gap-1 border-l border-border p-1", key === todayKey && "bg-primary/[0.04]")}>
        {shown.map((i) => (
          <ItemChip key={i.id} item={i} selected={selectedId === i.id} onPick={onPick} detail={detail} />
        ))}
        {list.length > shown.length && <small className="px-1 text-micro text-muted-foreground">+{list.length - shown.length} more</small>}
      </div>
    )
  }
  return (
    <div className="space-y-2">
      <div className="overflow-x-auto rounded-xl border border-border bg-card" role="grid" aria-label="Agents">
        <div className="min-w-[860px]">
          <div className={cn(GRID, "border-b border-border bg-muted/40")} role="row">
            <span />
            {days.map((d) => (
              <span key={dateKey(d)} role="columnheader">
                {dayHead(d, todayKey)}
              </span>
            ))}
          </div>
          {lanes.map((lane) => (
            <div key={lane.agent.id} role="row" className={cn(GRID, "border-b border-border")}>
              <span role="rowheader" className="flex min-w-0 flex-col justify-center px-2 py-2">
                <b className="truncate text-body font-medium">{lane.agent.name}</b>
                <small className="truncate text-label text-muted-foreground">{lane.agent.slug}</small>
              </span>
              {days.map((d) => dayCell(lane.byDay.get(dateKey(d)) ?? [], d, lane.agent.id))}
            </div>
          ))}
          {none.length > 0 && (
            <div role="row" className={cn(GRID, "border-b border-border bg-muted/20")}>
              <span role="rowheader" className="flex items-center gap-2 px-2 py-2">
                <User className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0">
                  <b className="block truncate text-body font-medium">No agent</b>
                  <small className="block truncate text-label text-muted-foreground">Nobody works on it</small>
                </span>
              </span>
              {days.map((d) => dayCell(none.filter((i) => i.day === dateKey(d)), d, "none"))}
            </div>
          )}
          {!lanes.length && !none.length && <p className="px-4 py-6 text-center text-body text-muted-foreground">Nothing this week.</p>}
        </div>
      </div>
      <p className="text-label text-muted-foreground">One row per agent: the routine starts and runs it has this week. Dates with no agent show at the bottom.</p>
    </div>
  )
}

/**
 * Agenda: Today, Tomorrow, then each day that has something, as quiet rows
 * (dot · time and name · what it is · who · Mine); the detail opens under the
 * row. A busy routine folds into one row.
 */
export function CalendarAgenda({
  items,
  scope,
  selectedId,
  onPick,
  detail,
  now = new Date(),
}: {
  items: CalendarItem[]
  scope: CalendarScope
  selectedId: string | null
  onPick: (id: string | null) => void
  detail?: CalendarDetail
  now?: Date
}) {
  const days = agendaLayout(items)
  const todayKey = dateKey(now)
  const row = (item: CalendarItem, group?: CalendarItem[]) => {
    const open = selectedId === item.id || (!!group && group.some((g) => g.id === selectedId))
    const picked = group ? (group.find((g) => g.id === selectedId) ?? item) : item
    return (
      <QuietRow
        key={item.id}
        id={item.id.replace(/[^a-zA-Z0-9_-]/g, "-")}
        tone={STATUS_TONE[item.status]}
        open={open}
        onToggle={() => onPick(open ? null : item.id)}
        title={
          <span data-calendar-item={item.id}>
            <span className="mr-2 inline-block w-11 font-mono text-label font-normal text-muted-foreground">{item.time ?? "Due"}</span>
            {item.title}
            {group && <span className="ml-1.5 font-mono text-label text-muted-foreground">×{group.length}</span>}
          </span>
        }
        reason={group ? `Planned · ${group[0].time}–${group.at(-1)!.time}` : item.subtitle}
        who={item.agents.length ? item.agents.map((a) => a.name).join(", ") : undefined}
        time={scope === "workspace" && item.mine ? "Mine" : undefined}
      >
        {detail ? detail(picked) : null}
      </QuietRow>
    )
  }
  return (
    <div className="grid gap-3.5" aria-label="Agenda">
      {days.map((d) => (
        <section key={d.key} aria-label={dayLabel(d.key, now)} className="grid gap-1">
          <header className="flex items-baseline gap-2 px-1">
            <b className="text-body font-semibold">{dayLabel(d.key, now)}</b>
            {(d.key === todayKey || d.key === dateKey(addDays(now, 1))) && (
              <small className="text-label text-muted-foreground">{new Date(`${d.key}T12:00:00`).toLocaleDateString("en-GB", { weekday: "short", day: "numeric", month: "short" })}</small>
            )}
          </header>
          <QuietList label={dayLabel(d.key, now)}>
            {d.rows.map((r) => (r.kind === "item" ? row(r.item) : row(r.items[0], r.items)))}
          </QuietList>
        </section>
      ))}
    </div>
  )
}

/** Month: whole weeks; three items a day, "+N more", a red dot when something failed. */
export function CalendarMonth({
  items,
  anchor,
  selectedId,
  onPick,
  onOpenDay,
  detail,
  now = new Date(),
}: {
  items: CalendarItem[]
  anchor: Date
  selectedId: string | null
  onPick: (id: string | null) => void
  detail?: CalendarDetail
  onOpenDay: (key: string) => void
  now?: Date
}) {
  const cells = monthLayout(items, anchor)
  const todayKey = dateKey(now)
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-card" role="grid" aria-label="Month">
      <div className="grid grid-cols-7 border-b border-border bg-muted/40" role="row">
        {weekdays.map((d) => (
          <span key={d} role="columnheader" className="px-2 py-1.5 text-label text-muted-foreground">
            {d}
          </span>
        ))}
      </div>
      <div className="grid grid-cols-7">
        {cells.map((c) => (
          <div
            key={c.key}
            data-testid={`month-day-${c.key}`}
            role="gridcell"
            className={cn(
              "flex min-h-14 min-w-0 flex-col gap-0.5 overflow-hidden border-b border-r border-border p-1 md:min-h-24 md:p-1.5 [&:nth-child(7n)]:border-r-0",
              !c.inMonth && "bg-foreground/[0.02] text-muted-foreground",
            )}
          >
            <header className="flex items-center gap-1">
              <button
                type="button"
                onClick={() => onOpenDay(c.key)}
                aria-label={`Open ${dayLabel(c.key, now)}, ${c.shown.length + c.more} ${c.shown.length + c.more === 1 ? "date" : "dates"}`}
                className={cn("kit-tap rounded-full px-1.5 text-label font-semibold hover:bg-muted", c.key === todayKey && "bg-primary text-primary-foreground hover:bg-primary")}
              >
                {c.date.getDate()}
              </button>
              {c.risk && <i role="img" aria-label="Something could not finish" className="size-2 rounded-full bg-destructive" />}
            </header>
            <div className="hidden min-w-0 flex-col gap-0.5 md:flex">
              {capWith([...c.shown, ...c.rest], c.shown.length, selectedId).map((i) => (
                <ItemChip key={i.id} item={i} selected={selectedId === i.id} onPick={onPick} detail={detail} compact />
              ))}
              {c.more > 0 && (
                <button type="button" onClick={() => onOpenDay(c.key)} className="kit-tap self-start px-1 text-micro text-muted-foreground hover:text-foreground">
                  +{c.more} more
                </button>
              )}
            </div>
            {c.shown.length > 0 && (
              <span className="px-1 font-mono text-micro text-muted-foreground md:hidden">{c.shown.length + c.more}</span>
            )}
          </div>
        ))}
      </div>
    </div>
  )
}
