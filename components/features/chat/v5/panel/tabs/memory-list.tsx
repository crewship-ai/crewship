"use client"

import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react"
import Link from "next/link"
import { Brain, ChevronDown, ChevronRight, Search, Trash2 } from "lucide-react"

import { memoryNoteLabel, type MemoryDocument } from "@/components/features/crews/memory-notes-browser"
import { entityHref } from "@/lib/entity-links"
import { cn } from "@/lib/utils"

import { useChatAgent } from "../../../chat-agent-context"
import { deletable, memoryEntries, useAgentMemoryDocs, type DeleteMemoryEntry } from "../../../right-panel-tabs/agent-memory-tab"
import { V5AboutYou } from "./about-you"

/** Days of the journal shown before "Show older". */
export const V5_MEMORY_RECENT_DAYS = 3
/** Above this many entries the tab offers a filter field. */
export const V5_MEMORY_FILTER_FROM = 10

/** One remembered line. `doc` and `raw` are what Delete needs; `deletable` only for bullets of AGENT.md / CREW.md. */
export interface V5MemoryItem { id: string; text: string; raw: string; doc: MemoryDocument; deletable: boolean }
export interface V5MemoryDay { id: string; label: string; doc: MemoryDocument; items: V5MemoryItem[] }
export interface V5MemoryModel { about: V5MemoryItem[]; pinned: V5MemoryItem[]; days: V5MemoryDay[]; crew: V5MemoryItem[]; unavailable: MemoryDocument[]; total: number }

const DAILY = /^daily\/(\d{4}-\d{2}-\d{2})\.md$/

/** Markdown to one calm line of text: no heading marks, emphasis, code ticks or link targets. */
export function plainMemoryText(line: string): string {
  return line
    .replace(/!?\[([^\]]*)\]\([^)]*\)/g, "$1")
    .replace(/(\*\*|__|\*|_|`)(.+?)\1/g, "$2")
    .replace(/^\s*(?:[-*+]|\d+[.)])\s+/, "")
    .replace(/^\s*>\s?/, "")
    .replace(/\s+/g, " ")
    .trim()
}

/**
 * A note's lines as entries: its "- " bullets (deletable where the server can
 * remove them), then each remaining non-heading line. Headings, rules, fences
 * and blank lines are not entries; a file's title is shown as meta instead.
 */
export function memoryItemsOf(doc: MemoryDocument): V5MemoryItem[] {
  if (doc.state !== "available" || !doc.content) return []
  const { entries, rest } = memoryEntries(doc.content)
  const canDelete = deletable(doc)
  const items: V5MemoryItem[] = entries.map((raw, i) => ({ id: `${doc.id}:b${i}`, text: plainMemoryText(raw), raw, doc, deletable: canDelete }))
  let fence = false
  rest.split("\n").forEach((line, i) => {
    if (/^\s*(```|~~~)/.test(line)) { fence = !fence; return }
    if (fence || /^\s*(#{1,6}\s|---+\s*$|\*\*\*+\s*$|<!--)/.test(line)) return
    const text = plainMemoryText(line)
    if (text) items.push({ id: `${doc.id}:l${i}`, text, raw: line, doc, deletable: false })
  })
  return items.filter((item) => item.text)
}

/** The panel's groups (newest day first). Pure, so the grouping is testable without a DOM. */
export function memoryModel(docs: readonly MemoryDocument[]): V5MemoryModel {
  const about: V5MemoryItem[] = []
  const pinned: V5MemoryItem[] = []
  const crew: V5MemoryItem[] = []
  const days: V5MemoryDay[] = []
  const unavailable: MemoryDocument[] = []
  // AGENT.md / CREW.md first, then the other knowledge files by name.
  const rank = (doc: MemoryDocument) => (doc.name === "AGENT.md" || doc.name === "CREW.md" ? 0 : 1)
  const sorted = [...docs].sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name))
  for (const doc of sorted) {
    if (doc.state !== "available") { unavailable.push(doc); continue }
    const day = DAILY.exec(doc.name)
    if (day) {
      // Crew journals stay on the crew's Memory page; the panel keeps this agent's days.
      if (doc.scope === "agent") days.push({ id: doc.id, label: memoryNoteLabel(doc), doc, items: memoryItemsOf(doc) })
      continue
    }
    const items = memoryItemsOf(doc)
    if (doc.name === "pins.md") pinned.push(...items)
    else if (doc.scope === "crew") crew.push(...items)
    else about.push(...items)
  }
  days.sort((a, b) => b.doc.name.localeCompare(a.doc.name))
  const nonEmptyDays = days.filter((day) => day.items.length > 0)
  const total = about.length + pinned.length + crew.length + nonEmptyDays.reduce((n, day) => n + day.items.length, 0)
  return { about, pinned, days: nonEmptyDays, crew, unavailable, total }
}

function matches(item: V5MemoryItem, query: string) {
  return !query || item.text.toLowerCase().includes(query)
}

const fileOf = (doc: MemoryDocument) => (doc.scope === "crew" ? `crew/${doc.name}` : doc.name)

/**
 * One remembered line: truncated, a click expands it with where it is kept
 * (`meta`), and with `onDelete` a Delete that asks first. Shared by every group.
 */
export function MemoryRow({ text, meta, onDelete, confirmText = "Delete this from memory?" }: { text: string; meta: ReactNode; onDelete?: () => Promise<void>; confirmText?: string }) {
  const [open, setOpen] = useState(false)
  const [confirming, setConfirming] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const remove = async () => {
    if (!onDelete) return
    setBusy(true)
    setError(null)
    try {
      await onDelete()
      setConfirming(false)
    } catch (err) {
      setError(err instanceof Error ? err.message : "The entry couldn't be deleted. Try again.")
    } finally {
      setBusy(false)
    }
  }
  return <li data-v5-memory-entry="" className="group/entry rounded-md hover:bg-accent/60">
    <div className="flex items-start gap-1">
      <button type="button" aria-expanded={open} onClick={() => setOpen((v) => !v)}
        className="flex min-w-0 flex-1 items-start gap-2 rounded-md px-1.5 py-1 text-left text-xs text-foreground/90 outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
        <span aria-hidden className="mt-[7px] size-1 shrink-0 rounded-full bg-muted-foreground/60" />
        <span className={cn("min-w-0 flex-1", open ? "whitespace-normal break-words [overflow-wrap:anywhere]" : "truncate")}>{text}</span>
      </button>
      {onDelete && !confirming && <button type="button" aria-label={`Delete “${text}”`} onClick={() => { setOpen(true); setConfirming(true) }}
        className="mt-0.5 inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground opacity-0 outline-none hover:bg-background hover:text-foreground focus-visible:opacity-100 focus-visible:ring-2 focus-visible:ring-ring group-hover/entry:opacity-100 coarse:size-[44px] coarse:opacity-100">
        <Trash2 className="size-3.5" aria-hidden />
      </button>}
    </div>
    {open && <p className="pb-1 pl-[22px] text-micro text-muted-foreground">{meta}</p>}
    {confirming && <div role="group" aria-label="Confirm delete" className="flex flex-wrap items-center gap-1.5 pb-1.5 pl-[22px] text-label">
      <span className="text-foreground">{confirmText}</span>
      <button type="button" onClick={() => void remove()} disabled={busy}
        className="rounded-md bg-destructive px-2 py-0.5 text-destructive-foreground disabled:opacity-60 coarse:min-h-[44px]">{busy ? "Deleting…" : "Delete"}</button>
      <button type="button" onClick={() => { setConfirming(false); setError(null) }} disabled={busy}
        className="rounded-md border px-2 py-0.5 disabled:opacity-60 coarse:min-h-[44px]">Cancel</button>
    </div>}
    {error && <p role="alert" className="pb-1 pl-[22px] text-label text-destructive">{error}</p>}
  </li>
}

function Entry({ item, onDelete }: { item: V5MemoryItem; onDelete?: DeleteMemoryEntry }) {
  return <MemoryRow text={item.text} meta={`${memoryNoteLabel(item.doc)} · ${fileOf(item.doc)}`}
    onDelete={item.deletable && onDelete ? () => onDelete(item.doc, item.raw) : undefined} />
}

export function Group({ id, title, count, defaultOpen, forceOpen, children }: { id: string; title: string; count?: number; defaultOpen: boolean; forceOpen?: boolean; children: ReactNode }) {
  const [open, setOpen] = useState(defaultOpen)
  const shown = forceOpen || open
  const bodyId = useId()
  return <section data-v5-memory-group={id} aria-label={title} className="border-b border-border/60 last:border-b-0">
    <button type="button" aria-expanded={shown} aria-controls={bodyId} onClick={() => setOpen(!shown)}
      className="flex w-full items-center gap-1.5 px-1 py-2 text-left text-micro font-semibold uppercase tracking-[0.04em] text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
      {shown ? <ChevronDown className="size-3" aria-hidden /> : <ChevronRight className="size-3" aria-hidden />}
      <span className="flex-1">{title}</span>
      {count !== undefined && <span className="tabular-nums font-normal normal-case tracking-normal">{count}</span>}
    </button>
    <div id={bodyId} hidden={!shown} className="pb-2">{children}</div>
  </section>
}

function Day({ day, query, onDelete, defaultOpen }: { day: V5MemoryDay; query: string; onDelete?: DeleteMemoryEntry; defaultOpen: boolean }) {
  const [open, setOpen] = useState(defaultOpen)
  const items = day.items.filter((item) => matches(item, query))
  if (!items.length) return null
  const shown = open || !!query
  return <li>
    <button type="button" aria-expanded={shown} onClick={() => setOpen(!shown)}
      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-muted-foreground outline-none hover:bg-accent/60 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
      {shown ? <ChevronDown className="size-3" aria-hidden /> : <ChevronRight className="size-3" aria-hidden />}
      <span className="flex-1 font-medium text-foreground/90">{day.label}</span>
      <span className="tabular-nums">{items.length}</span>
    </button>
    {shown && <ul className="pl-3">{items.map((item) => <Entry key={item.id} item={item} onDelete={onDelete} />)}</ul>}
  </li>
}

function Entries({ items, query, onDelete, empty }: { items: V5MemoryItem[]; query: string; onDelete?: DeleteMemoryEntry; empty: string }) {
  const shown = items.filter((item) => matches(item, query))
  return shown.length ? <ul>{shown.map((item) => <Entry key={item.id} item={item} onDelete={onDelete} />)}</ul>
    : <p className="px-1.5 py-1 text-xs text-muted-foreground">{query ? "Nothing matches." : empty}</p>
}

/**
 * P8, built to grow: plain-language groups with counts (About <agent>, Pinned,
 * About you, Recent days, Shared with the crew), each entry one line
 * that expands on click, file names only as meta. The journal is collapsed,
 * newest first, three days and then "Show older". Past ten entries a filter
 * field appears; a query opens every group it matches in.
 */
export function V5MemoryList({ agentId, workspaceId, onDeleteEntry, addedNow = 0, refreshKey }: { agentId: string; workspaceId: string | null; onDeleteEntry?: DeleteMemoryEntry; addedNow?: number; refreshKey?: string }) {
  const agent = useChatAgent()
  const name = agent?.name || "the agent"
  const { docs, failed, memoryOff, reload } = useAgentMemoryDocs(agentId, workspaceId)
  const [filter, setFilter] = useState("")
  const [olderShown, setOlderShown] = useState(false)
  const model = useMemo(() => memoryModel(docs ?? []), [docs])
  // A save or Undo from the chat's suggestion card changed the files: read them again.
  // The person's notes (About you) are read separately: they follow the same signal.
  const seenRefresh = useRef(refreshKey)
  const [aboutYouRefresh, setAboutYouRefresh] = useState(0)
  useEffect(() => {
    if (seenRefresh.current === refreshKey) return
    seenRefresh.current = refreshKey
    reload()
    setAboutYouRefresh((n) => n + 1)
  }, [refreshKey, reload])
  const onDelete = useMemo<DeleteMemoryEntry | undefined>(() => onDeleteEntry && (async (doc, entry) => {
    try { await onDeleteEntry(doc, entry) } finally { reload() } // a refusal also means the shown note may be stale
  }), [onDeleteEntry, reload])

  if (!workspaceId) return <p className="p-3 text-xs text-muted-foreground">Select a workspace to see this agent’s memory.</p>
  if (failed) return <p role="alert" className="p-3 text-xs text-muted-foreground">Memory could not be loaded.</p>
  if (!docs) return <p role="status" className="p-3 text-xs text-muted-foreground">Loading memory…</p>

  const query = filter.trim().toLowerCase()
  const count = (items: V5MemoryItem[]) => items.filter((item) => matches(item, query)).length
  const dayCount = model.days.reduce((n, day) => n + count(day.items), 0)
  const days = query || olderShown ? model.days : model.days.slice(0, V5_MEMORY_RECENT_DAYS)
  const older = model.days.length - V5_MEMORY_RECENT_DAYS

  return <div data-testid="v5-memory-list" className="px-2 pb-3 pt-1 text-xs">
    {model.total > V5_MEMORY_FILTER_FROM && <label className="mx-1 mb-1 mt-2 flex items-center gap-1.5 rounded-md border bg-background px-2 focus-within:ring-2 focus-within:ring-ring">
      <Search className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
      <input type="search" value={filter} onChange={(e) => setFilter(e.target.value)} placeholder="Filter memory" aria-label="Filter memory"
        className="min-h-8 min-w-0 flex-1 bg-transparent text-xs outline-none coarse:min-h-[44px]" />
    </label>}
    {memoryOff && model.total === 0 && !addedNow && <p className="flex items-center gap-2 px-1.5 py-2 text-muted-foreground"><Brain className="size-3.5" aria-hidden />Memory is off for {name}. Turn on Remember between runs in Manage memory.</p>}
    {!memoryOff && model.total === 0 && !addedNow && <p className="flex items-center gap-2 px-1.5 py-2 text-muted-foreground"><Brain className="size-3.5" aria-hidden />{name} has not saved anything yet.</p>}

    {model.about.length > 0 && <Group id="about" title={`About ${name}`} count={count(model.about)} defaultOpen forceOpen={!!query && count(model.about) > 0}>
      <Entries items={model.about} query={query} onDelete={onDelete} empty="Nothing yet." />
    </Group>}
    <V5AboutYou agentId={agentId} workspaceId={workspaceId} agentName={name} agentSlug={agent?.slug ?? null} query={query} refresh={aboutYouRefresh} />
    {model.pinned.length > 0 && <Group id="pinned" title="Pinned" count={count(model.pinned)} defaultOpen forceOpen={!!query && count(model.pinned) > 0}>
      <Entries items={model.pinned} query={query} onDelete={onDelete} empty="Nothing pinned." />
    </Group>}
    {model.days.length > 0 && <Group id="days" title="Recent days" count={dayCount} defaultOpen={false} forceOpen={!!query && dayCount > 0}>
      <ul>{days.map((day) => <Day key={day.id} day={day} query={query} onDelete={onDelete} defaultOpen={false} />)}</ul>
      {!query && older > 0 && <button type="button" onClick={() => setOlderShown((v) => !v)}
        className="ml-1.5 mt-1 text-micro text-primary hover:underline coarse:min-h-[44px]">{olderShown ? "Show fewer" : `Show older (${older})`}</button>}
    </Group>}
    {model.crew.length > 0 && <Group id="crew" title="Shared with the crew" count={count(model.crew)} defaultOpen={false} forceOpen={!!query && count(model.crew) > 0}>
      <Entries items={model.crew} query={query} onDelete={onDelete} empty="Nothing shared yet." />
    </Group>}

    {model.unavailable.length > 0 && <p className="px-1.5 pt-2 text-micro text-muted-foreground">{model.unavailable.length === 1 ? "One note" : `${model.unavailable.length} notes`} can’t be read right now.</p>}
    {agent?.slug && <p className="px-1.5 pt-2"><Link href={entityHref({ kind: "agent", slug: agent.slug, tab: "memory" })} className="text-micro text-primary hover:underline">Manage memory</Link></p>}
  </div>
}
