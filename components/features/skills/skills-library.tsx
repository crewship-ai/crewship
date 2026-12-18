"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { Archive, ArchiveRestore, Bot, ChevronDown, ExternalLink, X } from "lucide-react"

import { Button } from "@/components/ui/button"
import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { cn } from "@/lib/utils"
import { HolderStack } from "./skill-marks"
import {
  GROUP_LABEL,
  PAGE_SIZE,
  SORT_LABEL,
  attentionReasons,
  domainMeta,
  groupSkills,
  runtimeLabel,
  scanState,
  skillName,
  skillSource,
  skillTrust,
  sortSkills,
  type SkillGroup,
  type SkillRow,
  type SkillSort,
  isArchived,
  usesInWindow,
} from "./skills-model"

// The library (Harbor 4): one list of quiet rows that works for 20 skills or
// 2 000. A row opens its detail under itself (facts, who has it, Open and
// Give to agents); the full skill opens as a panel level. Sort and group live
// in the URL; 50 rows render and the next 50 load as you scroll (the API
// returns the whole catalog, so the window is client-side).

function fmt(n: number) {
  return n.toLocaleString("en-US").replace(/,/g, " ")
}

function Segmented<T extends string>({ label, value, options, onChange }: { label: string; value: T; options: [T, string][]; onChange: (v: T) => void }) {
  return (
    <div role="radiogroup" aria-label={label} className="inline-flex rounded-md bg-foreground/[0.05] p-0.5">
      {options.map(([v, l]) => (
        <button
          key={v}
          type="button"
          role="radio"
          aria-checked={value === v}
          onClick={() => onChange(v)}
          className={cn(
            "kit-tap rounded px-2 py-0.5 text-label transition-colors",
            value === v ? "bg-card font-medium text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground",
          )}
        >
          {l}
        </button>
      ))}
    </div>
  )
}

/** The row's dot: a flag is a problem, any other reason needs attention. */
export function skillTone(s: SkillRow): QuietTone {
  if (isArchived(s)) return "neutral"
  if (scanState(s) === "flagged") return "bad"
  return attentionReasons(s).length > 0 ? "attention" : "neutral"
}

function holdersWord(s: SkillRow): string {
  const n = s.installed_on?.length ?? 0
  return n === 0 ? "Not on any agent" : `${n} ${n === 1 ? "agent" : "agents"}`
}

/** What opens under a skill's row: the facts, who has it, and the actions (rule 6). */
function SkillRowDetail({ s, canGive, onOpen, onGive }: { s: SkillRow; canGive: boolean; onOpen: () => void; onGive: () => void }) {
  const src = skillSource(s)
  const trust = skillTrust(s)
  const holders = s.installed_on ?? []
  const reasons = attentionReasons(s)
  const facts = [src.label, domainMeta(s.category).label, trust.label, s.spdx_license, runtimeLabel(s.runtime)].filter(Boolean)
  return (
    <div className="flex flex-col gap-2.5 pt-1" data-slot="skill-row-detail">
      {s.description && <p className="text-control text-foreground/85">{s.description}</p>}
      <p className="text-label text-muted-foreground">{facts.join(" · ")}</p>
      {reasons.length > 0 && (
        <ul className="flex flex-col gap-1">
          {reasons.map((r) => (
            <li key={r.kind} className="text-label">
              <span className="font-medium text-foreground">{r.title}</span>
              <span className="text-muted-foreground"> · {r.detail}</span>
            </li>
          ))}
        </ul>
      )}
      <div className="flex min-w-0 items-center gap-2 text-label text-muted-foreground">
        {holders.length > 0 ? (
          <>
            <HolderStack agents={holders} max={6} />
            <span className="min-w-0 truncate">{holders.map((a) => a.agent_name).join(", ")}</span>
          </>
        ) : (
          <span>Not on any agent</span>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" onClick={onOpen}>
          Open
        </Button>
        {canGive && !isArchived(s) && (
          <Button size="sm" variant="outline" onClick={onGive}>
            <Bot className="size-3.5" aria-hidden />
            Give to agents
          </Button>
        )}
        {src.url && (
          <Button size="sm" variant="ghost" asChild>
            <a href={src.url} target="_blank" rel="noreferrer">
              <ExternalLink className="size-3.5" aria-hidden />
              Source
            </a>
          </Button>
        )}
      </div>
    </div>
  )
}

interface RowsProps {
  rows: SkillRow[]
  label: string
  sel: Set<string>
  selectable: boolean
  canGive: boolean
  openId: string | null
  onToggle: (id: string) => void
  onCheck: (id: string) => void
  onOpen: (id: string) => void
  onGive: (s: SkillRow) => void
}

/** Quiet rows (Harbor 4, rule 4): dot · name · when to use it · who has it · uses; the detail opens under the row. */
function Rows({ rows, label, sel, selectable, canGive, openId, onToggle, onCheck, onOpen, onGive }: RowsProps) {
  return (
    <QuietList label={label} className="rounded-card">
      {rows.map((s) => {
        const uses = usesInWindow(s)
        return (
          <QuietRow
            key={s.id}
            id={s.id}
            tone={skillTone(s)}
            title={skillName(s)}
            reason={s.description || undefined}
            who={holdersWord(s)}
            time={uses > 0 ? `${fmt(uses)} ${uses === 1 ? "use" : "uses"}` : undefined}
            select={selectable ? { checked: sel.has(s.id), shown: sel.size > 0, label: `Select ${skillName(s)}`, onToggle: () => onCheck(s.id) } : undefined}
            open={openId === s.id}
            onToggle={() => onToggle(s.id)}
          >
            <SkillRowDetail s={s} canGive={canGive} onOpen={() => onOpen(s.id)} onGive={() => onGive(s)} />
          </QuietRow>
        )
      })}
    </QuietList>
  )
}

export interface SkillsLibraryProps {
  rows: SkillRow[]
  sort: SkillSort
  group: SkillGroup
  onSort: (s: SkillSort) => void
  onGroup: (g: SkillGroup) => void
  onOpen: (id: string) => void
  /** Show all of a group: sets that group's facet. */
  onShowGroup: (group: Exclude<SkillGroup, "none">, key: string) => void
  /** Managers and above may give skills; others see no checkboxes. */
  canGive: boolean
  onGiveToCrew: (rows: SkillRow[]) => void
  /** Give one skill to agents (the action in a row's detail). Defaults to `onGiveToCrew([s])`. */
  onGive?: (s: SkillRow) => void
  /** Managers only: archive the selection, or restore it in the Archived view. */
  onLifecycle?: (rows: SkillRow[], action: "archive" | "restore") => void
  phone: boolean
  /** Say how many skills the list holds. Off while nothing narrows the view:
   *  the panel already counts it (Harbor 4, each fact once). */
  showCount?: boolean
  /** Rendered in place of the table when nothing matches. */
  empty?: React.ReactNode
}

export function SkillsLibrary({ rows, sort, group, onSort, onGroup, onOpen, onShowGroup, canGive, onGiveToCrew, onGive, onLifecycle, phone, showCount = true, empty }: SkillsLibraryProps) {
  const sorted = useMemo(() => sortSkills(rows, sort), [rows, sort])
  const quiet = useQuietOpen()
  const [limit, setLimit] = useState(PAGE_SIZE)
  const [sel, setSel] = useState<Set<string>>(new Set())
  const sentinel = useRef<HTMLDivElement>(null)

  // A new list starts at the first 50 again.
  useEffect(() => setLimit(PAGE_SIZE), [rows, sort, group])
  // Drop selections that the filters hid.
  useEffect(() => {
    setSel((cur) => {
      const ids = new Set(rows.map((r) => r.id))
      const next = new Set([...cur].filter((id) => ids.has(id)))
      return next.size === cur.size ? cur : next
    })
  }, [rows])

  const more = group === "none" && sorted.length > limit
  useEffect(() => {
    const el = sentinel.current
    if (!el || !more || typeof IntersectionObserver === "undefined") return
    const io = new IntersectionObserver((entries) => {
      if (entries.some((e) => e.isIntersecting)) setLimit((l) => l + PAGE_SIZE)
    })
    io.observe(el)
    return () => io.disconnect()
  }, [more, limit])

  const check = (id: string) =>
    setSel((s) => {
      const next = new Set(s)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  const selectable = canGive && !phone

  const toolbar = (
    <div className="flex flex-wrap items-center gap-2" data-slot="skills-library-toolbar">
      {showCount && <span className="text-label tabular-nums text-muted-foreground">{fmt(sorted.length)} {sorted.length === 1 ? "skill" : "skills"}</span>}
      <span className="flex-1" />
      <span className="text-label text-muted-foreground-soft">Sort</span>
      <Segmented label="Sort" value={sort} onChange={onSort} options={(Object.keys(SORT_LABEL) as SkillSort[]).map((k) => [k, SORT_LABEL[k]])} />
      {!phone && (
        <>
          <span className="text-label text-muted-foreground-soft">Group</span>
          <Segmented label="Group" value={group} onChange={onGroup} options={(Object.keys(GROUP_LABEL) as SkillGroup[]).map((k) => [k, GROUP_LABEL[k]])} />
        </>
      )}
    </div>
  )

  const list = (r: SkillRow[], label: string) => (
    <Rows
      rows={r}
      label={label}
      sel={sel}
      selectable={selectable}
      canGive={canGive}
      openId={quiet.openId}
      onToggle={quiet.toggle}
      onCheck={check}
      onOpen={onOpen}
      onGive={onGive ?? ((s) => onGiveToCrew([s]))}
    />
  )

  let body: React.ReactNode
  if (sorted.length === 0) body = empty
  else if (group !== "none" && !phone) {
    body = groupSkills(sorted, group).map((g) => (
      <section key={g.key} className="flex flex-col gap-1.5" aria-label={`${g.label} · ${g.rows.length}`}>
        <header className="flex items-center gap-2 px-1">
          <h3 className="type-group-head text-muted-foreground">
            {g.label} <span className="tabular-nums text-muted-foreground-soft">{g.rows.length}</span>
          </h3>
          {g.rows.length > 5 && (
            <button type="button" onClick={() => onShowGroup(group, g.key)} className="kit-tap ml-auto rounded px-1 text-label font-medium text-primary-hover hover:underline">
              Show all {g.rows.length} in {g.label} ›
            </button>
          )}
        </header>
        {list(g.rows.slice(0, 5), g.label)}
      </section>
    ))
  } else {
    body = (
      <>
        {list(sorted.slice(0, limit), "Skills")}
        <div className="flex flex-wrap items-center gap-3" ref={sentinel}>
          {more && (
            <Button variant="outline" size="sm" onClick={() => setLimit((l) => l + PAGE_SIZE)}>
              <ChevronDown className="size-3.5" aria-hidden />
              Load {PAGE_SIZE} more
            </Button>
          )}
          {sorted.length > PAGE_SIZE && (
            <span className="text-label text-muted-foreground-soft">
              Showing {fmt(Math.min(limit, sorted.length))} of {fmt(sorted.length)}
            </span>
          )}
        </div>
      </>
    )
  }

  const selectedRows = sorted.filter((s) => sel.has(s.id))

  return (
    <div className="flex flex-col gap-3" data-slot="skills-library">
      {toolbar}
      {body}
      {selectedRows.length > 0 && (
        <div
          role="toolbar"
          aria-label="Selected skills"
          data-slot="skills-bulk-bar"
          className="sticky bottom-4 z-10 mx-auto flex items-center gap-1.5 rounded-lg bg-foreground py-1.5 pl-3.5 pr-2 text-control text-background shadow-xl"
        >
          <span className="tabular-nums">{selectedRows.length} selected</span>
          <span className="mx-1 h-4 w-px bg-background/25" aria-hidden />
          <Button size="sm" variant="ghost" className="text-background hover:bg-background/15 hover:text-background" onClick={() => onGiveToCrew(selectedRows)}>
            <Bot className="size-3.5" aria-hidden />
            Give to crew
          </Button>
          {onLifecycle &&
            (selectedRows.every(isArchived) ? (
              <Button size="sm" variant="ghost" className="text-background hover:bg-background/15 hover:text-background" onClick={() => onLifecycle(selectedRows, "restore")}>
                <ArchiveRestore className="size-3.5" aria-hidden />
                Restore
              </Button>
            ) : (
              <Button size="sm" variant="ghost" className="text-background hover:bg-background/15 hover:text-background" onClick={() => onLifecycle(selectedRows, "archive")}>
                <Archive className="size-3.5" aria-hidden />
                Archive
              </Button>
            ))}
          <Button size="icon-sm" variant="ghost" aria-label="Clear selection" className="text-background hover:bg-background/15 hover:text-background" onClick={() => setSel(new Set())}>
            <X className="size-3.5" />
          </Button>
        </div>
      )}
    </div>
  )
}
