"use client"

import { useEffect, useRef, useState, type KeyboardEvent } from "react"
import Link from "next/link"
import { Bot, Brain, Check, ChevronDown, Lock, Plus, User, Users, X } from "lucide-react"
import { toast } from "@/lib/toast"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Sheet, SheetContent, SheetDescription, SheetTitle } from "@/components/ui/sheet"
import { useIsMobile } from "@/hooks/use-mobile"
import {
  ChatMemorySaveError,
  listChatMemorySaves,
  saveChatMemory,
  undoChatMemorySave,
  type ChatMemorySave,
  type MemoryDestination,
} from "@/lib/chat-v5-api"
import { looksLikeSecret, maskSecret } from "@/lib/memory-credential"
import { cn } from "@/lib/utils"
import { CardTile } from "./card-frame"
import { plural, savedBreakdown, type MemoryProposal } from "./memory-proposal-model"
import { useRememberStore } from "./memory-remember-store"
import type { V5CardContext } from "./types"

/**
 * "Remember from this chat" (Harbor 4 `c5rm`, owner-approved 3 Dec): the
 * agent's suggestion of what to remember, which the person edits and saves.
 * Nothing is saved until they choose. Each line has a checkbox, inline-edited
 * text (Enter saves, Esc cancels), a destination (About <agent>, About you,
 * Crew) and a remove. A line that looks like a password or key is locked,
 * unchecked and masked; the server refuses one too. Save is one request,
 * idempotent by the proposal id, and Undo removes exactly what it saved.
 */

const DEST: Record<MemoryDestination, { icon: typeof Bot; label: (agent: string) => string; hint: (agent: string, crew: string) => string }> = {
  agent: { icon: Bot, label: (agent) => `About ${agent}`, hint: (agent) => `${agent}’s own memory` },
  you: { icon: User, label: () => "About you", hint: () => "Personal, only you see it" },
  crew: { icon: Users, label: () => "Crew", hint: (_agent, crew) => `Shared with ${crew}` },
}
const ORDER: MemoryDestination[] = ["agent", "you", "crew"]

const TARGET = "coarse:min-h-[44px]"

export interface MemoryRow {
  key: string
  text: string
  destination: MemoryDestination
  on: boolean
  secret: boolean
  /** Added with "Add your own" and not yet committed: Esc removes it. */
  fresh?: boolean
}

/**
 * The save's operation id: the proposal id, then `~1`, `~2`… for each save
 * after an Undo. A retry of one save keeps its id (idempotent); a save after
 * Undo must not replay the undone one.
 */
export function saveOperationId(proposalId: string, attempt: number): string {
  return attempt === 0 ? proposalId : `${proposalId.slice(0, 56)}~${attempt}`
}

export function isSaveOfProposal(operationId: string, proposalId: string): boolean {
  return operationId === proposalId || operationId.startsWith(`${proposalId.slice(0, 56)}~`)
}

export type MemoryCardPhase = "proposal" | "saving" | "saved" | "undoing" | "empty" | "closed" | "dismissed"

let rowSeq = 0
const rowKey = () => `r${++rowSeq}`

export function rowsFromProposal(proposal: MemoryProposal): MemoryRow[] {
  return proposal.items.map((item) => ({ key: rowKey(), text: item.text, destination: item.destination, on: !item.secret, secret: item.secret }))
}

/** The lines a save sends: checked, not a secret, with text. */
export function rowsToSave(rows: readonly MemoryRow[]): { text: string; destination: MemoryDestination }[] {
  return rows.filter((row) => row.on && !row.secret && row.text.trim()).map((row) => ({ text: row.text.trim(), destination: row.destination }))
}

/** The list with the open edit applied; an emptied line goes away. */
function withEdit(rows: MemoryRow[], editing: { key: string; draft: string } | null): MemoryRow[] {
  if (!editing) return rows
  const text = editing.draft.replace(/\s+/g, " ").trim()
  if (!text) return rows.filter((row) => row.key !== editing.key)
  const secret = looksLikeSecret(text)
  return rows.map((row) => row.key !== editing.key ? row
    : { ...row, text, secret, on: secret ? false : row.on || !!row.fresh, fresh: false })
}

function DestinationChip({ row, agentName, crewName, phone, disabled, onChange }: {
  row: MemoryRow; agentName: string; crewName: string; phone: boolean; disabled: boolean; onChange: (destination: MemoryDestination) => void
}) {
  const dest = DEST[row.destination]
  const Icon = dest.icon
  const chip = cn("inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-micro text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-50",
    phone ? "coarse:min-h-[44px] px-3 text-label" : TARGET)
  if (phone) {
    // Phone: a tap moves the line to the next destination.
    const next = ORDER[(ORDER.indexOf(row.destination) + 1) % ORDER.length]
    return <button type="button" className={chip} disabled={disabled} data-testid="v5-memory-dest"
      aria-label={`Save to: ${dest.label(agentName)}. Tap to change`} onClick={() => onChange(next)}>
      <Icon className="size-3" aria-hidden="true" /><span>{dest.label(agentName)}</span>
    </button>
  }
  return <DropdownMenu>
    <DropdownMenuTrigger asChild disabled={disabled}>
      <button type="button" className={chip} data-testid="v5-memory-dest" aria-label={`Save to: ${dest.label(agentName)}`} title="Where this is saved">
        <Icon className="size-3" aria-hidden="true" /><span>{dest.label(agentName)}</span><ChevronDown className="size-3" aria-hidden="true" />
      </button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="start" className="w-64" aria-label="Save to">
      <DropdownMenuRadioGroup value={row.destination} onValueChange={(value) => onChange(value as MemoryDestination)}>
        {ORDER.map((key) => {
          const D = DEST[key]
          const KeyIcon = D.icon
          return <DropdownMenuRadioItem key={key} value={key} className="gap-2 py-1.5">
            <KeyIcon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <span className="flex flex-col"><span className="text-body">{D.label(agentName)}</span><span className="text-micro text-muted-foreground">{D.hint(agentName, crewName)}</span></span>
          </DropdownMenuRadioItem>
        })}
      </DropdownMenuRadioGroup>
    </DropdownMenuContent>
  </DropdownMenu>
}

/** The editable card: rows, Add your own, the scope picker and the footer. */
export function V5MemoryProposalCard({ agentName, crewName = "the crew", rows, setRows, phone, busy, error, errorIndex, scope, lastSavedAt, onScope, onSave, onDismiss, inSheet }: {
  agentName: string
  crewName?: string
  rows: MemoryRow[]
  setRows: (update: (rows: MemoryRow[]) => MemoryRow[]) => void
  phone: boolean
  busy: boolean
  error?: string
  errorIndex?: number
  scope: "all" | "since"
  lastSavedAt?: string
  onScope?: (scope: "all" | "since") => void
  /** Gets the lines as they are on screen, the open edit included. */
  onSave: (rows: MemoryRow[]) => void
  onDismiss: () => void
  inSheet?: boolean
}) {
  const [editing, setEditing] = useState<{ key: string; draft: string } | null>(null)
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => { if (editing) input.current?.focus() }, [editing?.key]) // eslint-disable-line react-hooks/exhaustive-deps -- focus on entering edit only

  // Enter (or leaving the field) keeps the edit; an emptied line goes away.
  const commit = () => {
    if (!editing) return
    setEditing(null)
    setRows((list) => withEdit(list, editing))
  }
  const save = () => {
    const lines = withEdit(rows, editing)
    setEditing(null)
    setRows(() => lines)
    onSave(lines)
  }
  const cancel = () => {
    if (!editing) return
    setRows((list) => list.filter((row) => !(row.key === editing.key && row.fresh)))
    setEditing(null)
  }
  const onKey = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Enter" && !event.nativeEvent.isComposing) { event.preventDefault(); event.stopPropagation(); commit() }
    else if (event.key === "Escape") { event.preventDefault(); event.stopPropagation(); cancel() }
  }
  const addOwn = () => {
    commit()
    const key = rowKey()
    setRows((list) => [...list, { key, text: "", destination: "you", on: true, secret: false, fresh: true }])
    setEditing({ key, draft: "" })
  }

  const count = rowsToSave(withEdit(rows, editing)).length
  const since = lastSavedAt ? new Date(lastSavedAt) : null
  const sinceLabel = since && !Number.isNaN(since.getTime())
    ? `Since ${since.toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}`
    : "Nothing saved from this chat yet"
  const scopePicker = onScope && <DropdownMenu>
    <DropdownMenuTrigger asChild disabled={busy}>
      <button type="button" data-testid="v5-memory-scope" title={`Which part of the chat ${agentName} reads`}
        className={cn("inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-1 text-label text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring", TARGET)}>
        {scope === "since" ? "Since last memory update" : "Whole chat"}<ChevronDown className="size-3" aria-hidden="true" />
      </button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" className="w-64" aria-label="Which part of the chat">
      <DropdownMenuRadioGroup value={scope} onValueChange={(value) => { if (value !== scope) onScope(value as "all" | "since") }}>
        <DropdownMenuRadioItem value="all" className="py-1.5"><span className="flex flex-col"><span className="text-body">Whole chat</span><span className="text-micro text-muted-foreground">Everything in this chat</span></span></DropdownMenuRadioItem>
        <DropdownMenuRadioItem value="since" disabled={!lastSavedAt} className="py-1.5"><span className="flex flex-col"><span className="text-body">Since last memory update</span><span className="text-micro text-muted-foreground">{sinceLabel}</span></span></DropdownMenuRadioItem>
      </DropdownMenuRadioGroup>
    </DropdownMenuContent>
  </DropdownMenu>

  return <section role="group" aria-label="Memory suggestions" aria-busy={busy || undefined} data-testid="v5-memory-card"
    className={cn("w-full text-sm", inSheet ? "" : "my-1.5 max-w-[520px] rounded-xl border border-border bg-background px-4 py-3.5")}>
    <header className="flex items-start gap-3">
      <CardTile tone="routine"><Brain /></CardTile>
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <p className="font-semibold leading-snug text-foreground [overflow-wrap:anywhere]">{agentName} suggests remembering {plural(rows.length, "thing")}</p>
        <p className="text-label leading-snug text-muted-foreground">From this chat · nothing is saved until you choose</p>
      </div>
      {scopePicker}
    </header>
    <ul className="mt-3 flex flex-col gap-1" aria-label="Suggested lines">
      {rows.map((row, index) => {
        const failed = errorIndex === index
        if (row.secret) {
          return <li key={row.key} data-testid="v5-memory-row" data-secret="true" className={cn("flex items-start gap-2 rounded-lg bg-muted/40 px-2 py-1.5", failed && "ring-1 ring-destructive")}>
            <input type="checkbox" disabled checked={false} aria-label="Can’t save this line" className={cn("mt-1 size-4 shrink-0", phone && "size-5")} />
            <span className="flex min-w-0 flex-1 flex-col gap-0.5">
              <span className="text-body text-muted-foreground [overflow-wrap:anywhere]">{maskSecret(row.text)}</span>
              <span className="flex items-start gap-1 text-micro text-muted-foreground">
                <Lock className="mt-0.5 size-3 shrink-0" aria-hidden="true" />
                <span>Not saved: looks like a password or key. Keep secrets in the Vault. <Link href="/credentials" className="font-medium text-primary underline-offset-2 hover:underline">Open Vault</Link></span>
              </span>
            </span>
            <button type="button" aria-label="Remove this line" title="Remove" disabled={busy}
              onClick={() => setRows((list) => list.filter((r) => r.key !== row.key))}
              className={cn("inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground", "coarse:size-[44px]")}><X className="size-3.5" aria-hidden="true" /></button>
          </li>
        }
        const isEditing = editing?.key === row.key
        return <li key={row.key} data-testid="v5-memory-row" className={cn("flex items-start gap-2 rounded-lg px-2 py-1.5", !row.on && "opacity-60", isEditing && "bg-muted/40", failed && "ring-1 ring-destructive")}>
          <input type="checkbox" checked={row.on} disabled={busy} aria-label={`Save: ${row.text || "new line"}`}
            onChange={() => setRows((list) => list.map((r) => r.key === row.key ? { ...r, on: !r.on } : r))}
            className={cn("mt-1 size-4 shrink-0 accent-primary", phone && "size-5")} />
          <span className="flex min-w-0 flex-1 flex-col items-start gap-1">
            {isEditing ? <>
              <input ref={input} value={editing.draft} onChange={(e) => setEditing({ key: row.key, draft: e.target.value })} onKeyDown={onKey} onBlur={commit}
                maxLength={500} placeholder="e.g. Harbor Goods uses net-30 terms" aria-label={`Edit what ${agentName} should remember`} autoComplete="off"
                className={cn("w-full rounded-md border bg-background px-2 py-1 text-body outline-none focus-visible:ring-2 focus-visible:ring-ring", TARGET)} />
              <span className="text-micro text-muted-foreground">{phone ? "Return saves the line" : "Enter saves the line · Esc cancels"}</span>
            </> : <button type="button" disabled={busy} title="Click to edit" onClick={() => { commit(); setEditing({ key: row.key, draft: row.text }) }}
              className={cn("rounded px-0.5 text-left text-body text-foreground hover:bg-muted/60 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring [overflow-wrap:anywhere]", phone && "coarse:min-h-[44px]")}>{row.text}</button>}
            <DestinationChip row={row} agentName={agentName} crewName={crewName} phone={phone} disabled={busy}
              onChange={(destination) => setRows((list) => list.map((r) => r.key === row.key ? { ...r, destination } : r))} />
          </span>
          <button type="button" aria-label="Remove this line" title="Remove" disabled={busy}
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => { if (isEditing) setEditing(null); setRows((list) => list.filter((r) => r.key !== row.key)) }}
            className={cn("inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground", "coarse:size-[44px]")}><X className="size-3.5" aria-hidden="true" /></button>
        </li>
      })}
    </ul>
    <button type="button" onClick={addOwn} disabled={busy || rows.length >= 12}
      className={cn("mt-1 inline-flex items-center gap-1 rounded-md px-2 py-1 text-label font-medium text-primary hover:bg-muted disabled:opacity-50", TARGET)}>
      <Plus className="size-3.5" aria-hidden="true" />Add your own
    </button>
    {error && <p role="alert" className="mt-2 text-label text-destructive">{error}</p>}
    <footer className="mt-3 flex flex-wrap items-center gap-2">
      <Button type="button" size="sm" disabled={busy || count === 0} onMouseDown={(e) => e.preventDefault()} onClick={save} className={TARGET}>
        {busy ? "Saving…" : count ? `Save ${count} to memory` : "Nothing selected"}
      </Button>
      <Button type="button" size="sm" variant="ghost" disabled={busy} onClick={() => { cancel(); onDismiss() }} className={TARGET}>Not now</Button>
    </footer>
  </section>
}

const dismissKey = (ctx: V5CardContext, proposalId: string) => `chat-v5-memory-dismissed:${JSON.stringify([ctx.workspaceId, ctx.userId, ctx.chatId, proposalId])}`

function wasDismissed(ctx: V5CardContext, proposalId: string): boolean {
  try { return localStorage.getItem(dismissKey(ctx, proposalId)) === "1" } catch { return false }
}

/** The card wired to the save routes, for one propose_memory call. */
export function V5MemoryProposalCardContainer({ proposal, partId, ctx }: { proposal: MemoryProposal; partId: string; ctx: V5CardContext }) {
  const memory = ctx.memoryReview
  const phone = useIsMobile()
  const replaced = !!memory?.latestPartId && memory.latestPartId !== partId
  const [rows, setRowsState] = useState<MemoryRow[]>(() => rowsFromProposal(proposal))
  const [phase, setPhase] = useState<MemoryCardPhase>(() => {
    const dismissed = wasDismissed(ctx, proposal.proposalId)
    if (proposal.state === "empty") return dismissed ? "closed" : "empty"
    return dismissed ? "dismissed" : "proposal"
  })
  const [save, setSave] = useState<ChatMemorySave | null>(null)
  // Saves of this proposal so far (any state): each save after an Undo is a new operation.
  const [attempts, setAttempts] = useState(0)
  const [lastSavedAt, setLastSavedAt] = useState<string>()
  const [error, setError] = useState<{ message: string; index?: number }>()
  const [sheetOpen, setSheetOpen] = useState(false)
  const autoOpened = useRef(false)
  const setRows = (update: (rows: MemoryRow[]) => MemoryRow[]) => { setRowsState(update); setError(undefined) }
  const target = memory?.agentId ? { agentId: memory.agentId, chatId: ctx.chatId, workspaceId: ctx.workspaceId } : null

  // After a reload: was this proposal saved (or undone) already, and when was the last save?
  useEffect(() => {
    if (!target || proposal.state !== "proposal") return
    const controller = new AbortController()
    listChatMemorySaves(target, controller.signal).then((list) => {
      if (controller.signal.aborted) return
      setLastSavedAt(list.last_saved_at)
      const mine = list.saves.filter((s) => isSaveOfProposal(s.operation_id, proposal.proposalId))
      setAttempts((n) => Math.max(n, mine.length))
      const saved = mine.find((s) => s.state === "saved")
      if (saved) { setSave(saved); setPhase("saved") }
    }).catch(() => { /* the card still works; Save answers authoritatively */ })
    return () => controller.abort()
  }, [target?.agentId, ctx.chatId, ctx.workspaceId, proposal.proposalId]) // eslint-disable-line react-hooks/exhaustive-deps -- once per proposal

  // Phone: the newest suggestion opens as a bottom sheet once; the peek row reopens it.
  useEffect(() => {
    if (phone && !replaced && phase === "proposal" && !autoOpened.current && !ctx.turnStreaming) { autoOpened.current = true; setSheetOpen(true) }
  }, [phone, replaced, phase, ctx.turnStreaming])

  const agentName = ctx.agentName
  const onSave = async (rows: MemoryRow[]) => {
    const items = rowsToSave(rows)
    if (!target || items.length === 0 || phase === "saving") return
    setPhase("saving"); setError(undefined)
    // The index the server names is of the lines sent; map it back to the row.
    const sent = rows.map((row, i) => ({ row, i })).filter(({ row }) => row.on && !row.secret && row.text.trim())
    try {
      const result = await saveChatMemory(target, saveOperationId(proposal.proposalId, attempts), items)
      if (result.state !== "saved") throw new ChatMemorySaveError("Memory couldn't be saved. Try again.", 409, undefined, "save_undone")
      setAttempts((n) => n + 1)
      setSave(result); setPhase("saved"); setSheetOpen(false); setLastSavedAt(result.saved_at)
      useRememberStore.getState().bump()
      useRememberStore.getState().setJustSaved({ agentId: target.agentId, chatId: ctx.chatId, saveId: result.id, agentName, items: result.items })
    } catch (err) {
      setPhase("proposal")
      // That operation id was undone (another tab, or the list did not load): the next Save takes a new one.
      if (err instanceof ChatMemorySaveError && err.code === "save_undone") setAttempts((n) => n + 1)
      const index = err instanceof ChatMemorySaveError && err.index !== undefined ? sent[err.index]?.i : undefined
      setError({ message: err instanceof Error ? err.message : "Memory couldn't be saved. Try again.", index })
    }
  }
  const onUndo = async () => {
    if (!target || !save || phase === "undoing") return
    setPhase("undoing")
    try {
      await undoChatMemorySave(target, save.id)
      setSave(null); setPhase("proposal")
      const store = useRememberStore.getState()
      if (store.justSaved?.saveId === save.id) store.setJustSaved(null)
      store.bump()
      toast.success("Undone · nothing from this save is in memory")
    } catch (err) {
      setPhase("saved")
      toast.error(err instanceof Error ? err.message : "Undo didn't work. Try again.")
    }
  }
  const onDismiss = () => {
    try { localStorage.setItem(dismissKey(ctx, proposal.proposalId), "1") } catch { /* hidden for this view only */ }
    setSheetOpen(false); setPhase(proposal.state === "empty" ? "closed" : "dismissed")
  }
  const onScope = memory?.request && !replaced ? (scope: "all" | "since") => {
    if (scope === "since" && !lastSavedAt) return
    void memory.request!(scope === "since" ? { scope: "since", since: lastSavedAt! } : { scope: "all" })
  } : undefined

  if (phase === "closed") return null
  if (phase === "empty") {
    return <div role="status" data-testid="v5-memory-empty" className="my-1.5 flex max-w-[520px] flex-wrap items-center gap-2 rounded-xl border border-border bg-background px-3 py-2 text-body text-muted-foreground">
      <Brain className="size-4 shrink-0" aria-hidden="true" /><span className="flex-1">Nothing new to remember from this chat.</span>
      <Button type="button" size="sm" variant="outline" onClick={onDismiss} className={TARGET}>Close</Button>
    </div>
  }
  if (phase === "saved" || phase === "undoing") {
    const counts = save?.counts ?? {}
    const total = save ? save.items.length : 0
    return <div role="status" data-testid="v5-memory-saved" className="my-1.5 flex max-w-[520px] flex-wrap items-center gap-x-2 gap-y-1 text-body text-muted-foreground">
      <Check className="size-4 shrink-0 text-success" aria-hidden="true" />
      <span>Saved {plural(total, "thing")} · {savedBreakdown(counts, agentName)}</span>
      {!replaced && <>
        <span aria-hidden="true">·</span>
        <button type="button" disabled={phase === "undoing"} onClick={() => void onUndo()} className={cn("font-medium text-primary underline-offset-2 hover:underline disabled:opacity-50", TARGET)}>{phase === "undoing" ? "Undoing…" : "Undo"}</button>
      </>}
      {memory?.onOpenMemory && <>
        <span aria-hidden="true">·</span>
        <button type="button" onClick={memory.onOpenMemory} className={cn("font-medium text-primary underline-offset-2 hover:underline", TARGET)}>Open memory</button>
      </>}
    </div>
  }
  if (replaced) {
    return <p data-testid="v5-memory-replaced" className="my-1 flex items-center gap-2 text-label text-muted-foreground">
      <Brain className="size-3.5 shrink-0" aria-hidden="true" />Earlier suggestions from {agentName}, replaced by a newer list below.
    </p>
  }
  if (phase === "dismissed") {
    return <p role="status" data-testid="v5-memory-dismissed" className="my-1 flex flex-wrap items-center gap-2 text-label text-muted-foreground">
      <Brain className="size-3.5 shrink-0" aria-hidden="true" />Nothing saved from these suggestions.
      <button type="button" onClick={() => { try { localStorage.removeItem(dismissKey(ctx, proposal.proposalId)) } catch { /* fine */ } setPhase("proposal"); if (phone) setSheetOpen(true) }}
        className={cn("font-medium text-primary underline-offset-2 hover:underline", TARGET)}>Review again</button>
    </p>
  }
  const card = (inSheet: boolean) => <V5MemoryProposalCard agentName={agentName} crewName={ctx.crewName} rows={rows} setRows={setRows} phone={phone}
    busy={phase === "saving" || !target} error={!target ? "Memory isn't available in this chat." : error?.message} errorIndex={error?.index}
    scope={memory?.scope ?? "all"} lastSavedAt={lastSavedAt} onScope={onScope} onSave={(lines) => void onSave(lines)} onDismiss={onDismiss} inSheet={inSheet} />
  if (!phone) return card(false)
  return <>
    <div data-testid="v5-memory-peek" className="my-1.5 flex max-w-[520px] items-center gap-3 rounded-xl border border-border bg-background px-3 py-2.5">
      <CardTile tone="routine"><Brain /></CardTile>
      <span className="flex min-w-0 flex-1 flex-col">
        <span className="text-body font-semibold text-foreground">{agentName} suggests remembering {plural(rows.length, "thing")}</span>
        <span className="text-label text-muted-foreground">Nothing is saved until you choose</span>
      </span>
      <Button type="button" size="sm" onClick={() => setSheetOpen(true)} className="coarse:min-h-[44px]">Review</Button>
    </div>
    <Sheet open={sheetOpen} onOpenChange={setSheetOpen}>
      <SheetContent side="bottom" className="max-h-[85vh] overflow-y-auto rounded-t-xl px-4 pb-6 pt-4">
        <SheetTitle className="sr-only">Memory suggestions</SheetTitle>
        <SheetDescription className="sr-only">Choose what {agentName} should remember from this chat. Nothing is saved until you choose.</SheetDescription>
        {card(true)}
      </SheetContent>
    </Sheet>
  </>
}

/** Destination labels, for the Memory tab's "Added just now". */
export function memoryDestinationLabel(destination: MemoryDestination, agentName: string): string {
  return DEST[destination].label(agentName)
}
