"use client"

import { useCallback, useMemo, useState } from "react"
import Link from "next/link"
import { Brain, Trash2 } from "lucide-react"
import { MarkdownContent } from "@/components/features/issues/markdown-content"
import { useWorkspaceResource } from "@/components/features/crews/memory-workspace"
import { memoryNoteLabel, type MemoryDocument } from "@/components/features/crews/memory-notes-browser"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { entityHref } from "@/lib/entity-links"
import { useChatAgent } from "../chat-agent-context"
import { PreferencesTab } from "./preferences-tab"

interface Inventory { documents: MemoryDocument[] }

// Knowledge first, then the newest daily notes. Chat shows a short read-only
// view; settings, history, export and Forget stay on the agent's Memory page.
const DAILY_NOTES = 3

function ordered(docs: MemoryDocument[]) {
  const knowledge = docs.filter((doc) => !doc.name.startsWith("daily/")).sort((a, b) => (a.name === "AGENT.md" || a.name === "CREW.md" ? -1 : b.name === "AGENT.md" || b.name === "CREW.md" ? 1 : a.name.localeCompare(b.name)))
  const daily = docs.filter((doc) => doc.name.startsWith("daily/")).sort((a, b) => b.name.localeCompare(a.name)).slice(0, DAILY_NOTES)
  return [...knowledge, ...daily]
}

/** Removes one entry; rejects with an Error whose message is for the person. */
export type DeleteMemoryEntry = (doc: MemoryDocument, entry: string) => Promise<void>

// Same rule as the server: "-" or "*", then spaces or tabs.
const BULLET = /^\s*[-*][ \t]+(.*\S)\s*$/
const FENCE = /^\s*(```|~~~)/

/** The "- entry" bullets of a note (outside fenced code blocks), in file order, and the rest of its text. */
export function memoryEntries(content: string): { entries: string[]; rest: string } {
  const entries: string[] = []
  const rest: string[] = []
  let fence: string | null = null
  for (const line of content.split("\n")) {
    const opens = FENCE.exec(line)
    if (fence) {
      if (opens && opens[1] === fence) fence = null
      rest.push(line)
      continue
    }
    if (opens) {
      fence = opens[1]
      rest.push(line)
      continue
    }
    const match = BULLET.exec(line)
    if (match) entries.push(match[1].split(/\s+/).join(" "))
    else rest.push(line)
  }
  return { entries, rest: rest.join("\n").trim() }
}

export function deletable(doc: MemoryDocument) {
  return doc.state === "available" && ((doc.scope === "agent" && doc.name === "AGENT.md") || (doc.scope === "crew" && doc.name === "CREW.md"))
}

function EntryRow({ doc, entry, onDelete }: { doc: MemoryDocument; entry: string; onDelete: DeleteMemoryEntry }) {
  const [confirming, setConfirming] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const remove = async () => {
    setBusy(true)
    setError(null)
    try {
      await onDelete(doc, entry)
      setConfirming(false)
    } catch (err) {
      setError(err instanceof Error ? err.message : "The entry couldn't be deleted. Try again.")
    } finally {
      setBusy(false)
    }
  }
  return <li className="group rounded-md px-1 py-0.5 hover:bg-muted/50">
    <div className="flex items-start gap-1.5">
      <span className="min-w-0 flex-1 break-words text-xs text-muted-foreground [overflow-wrap:anywhere]">{entry}</span>
      {!confirming && <button type="button" aria-label={`Delete “${entry}”`} onClick={() => setConfirming(true)}
        className="inline-flex size-6 coarse:size-[44px] shrink-0 items-center justify-center rounded text-muted-foreground opacity-70 hover:bg-accent hover:text-foreground hover:opacity-100 focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
        <Trash2 className="size-3.5" aria-hidden />
      </button>}
    </div>
    {confirming && <div role="group" aria-label="Confirm delete" className="mt-1 flex flex-wrap items-center gap-1.5 text-label">
      <span className="text-foreground">Delete this from memory?</span>
      <button type="button" onClick={() => void remove()} disabled={busy}
        className="rounded-md bg-destructive px-2 py-0.5 coarse:min-h-[44px] text-destructive-foreground disabled:opacity-60">{busy ? "Deleting…" : "Delete"}</button>
      <button type="button" onClick={() => { setConfirming(false); setError(null) }} disabled={busy}
        className="rounded-md border px-2 py-0.5 coarse:min-h-[44px] disabled:opacity-60">Cancel</button>
    </div>}
    {error && <p role="alert" className="mt-1 text-label text-destructive">{error}</p>}
  </li>
}

function Note({ doc, onDelete }: { doc: MemoryDocument; onDelete?: DeleteMemoryEntry }) {
  if (onDelete && deletable(doc) && doc.content) {
    const { entries, rest } = memoryEntries(doc.content)
    if (entries.length > 0) return <li className="rounded-lg border border-border/60 bg-card p-2.5">
      <p className="mb-1 text-micro font-medium text-foreground">{memoryNoteLabel(doc)}</p>
      <div tabIndex={0} role="region" aria-label={`${memoryNoteLabel(doc)} note`} className="max-h-64 overflow-y-auto rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
        {rest && <MarkdownContent className="mb-1 break-words text-xs text-muted-foreground [overflow-wrap:anywhere]">{rest}</MarkdownContent>}
        <ul aria-label={`${memoryNoteLabel(doc)} entries`} className="space-y-0.5">
          {entries.map((entry, i) => <EntryRow key={`${i}:${entry}`} doc={doc} entry={entry} onDelete={onDelete} />)}
        </ul>
      </div>
    </li>
  }
  return <li className="rounded-lg border border-border/60 bg-card p-2.5">
    <p className="mb-1 text-micro font-medium text-foreground">{memoryNoteLabel(doc)}</p>
    {doc.state === "available"
      // Focusable so a long note scrolls with the keyboard, not only the mouse.
      ? <div tabIndex={0} role="region" aria-label={`${memoryNoteLabel(doc)} note`} className="max-h-48 overflow-y-auto rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
        <MarkdownContent className="break-words text-xs text-muted-foreground [overflow-wrap:anywhere] [&_ul]:list-disc [&_ol]:list-decimal">{doc.content || "This note is empty."}</MarkdownContent>
      </div>
      : <p className="text-xs text-muted-foreground">{doc.state === "restricted" ? "Agents write this from conversations, also private ones. Owners, admins and managers can read it." : "This note is unavailable right now."}</p>}
  </li>
}

/**
 * What the agent and its crew remember, plus the viewer's own preferences.
 * Read-only unless onDeleteEntry is passed (Chat v5 P8): then each entry of
 * AGENT.md and CREW.md has a Delete with a confirm step.
 */
/**
 * The agent's and its crew's memory documents for this reader, read again after
 * the agent's runs and a reconnect. `docs` is null until the first read; the
 * last good read stays while a refresh is in flight.
 */
export function useAgentMemoryDocs(agentId: string, workspaceId: string | null) {
  const [revision, setRevision] = useState(0)
  // Memory is written during and at the end of a run; there is no memory event.
  const reload = useCallback(() => setRevision((n) => n + 1), [])
  // Only this agent's finished run can have written its memory. A failed,
  // cancelled or timed-out run (run.failed) may have written it too.
  const reloadForAgent = useCallback((event: { payload: Record<string, unknown> }) => { if (event.payload?.agent_id === agentId) reload() }, [agentId, reload])
  useRealtimeEventSafe("run.completed", reloadForAgent)
  useRealtimeEventSafe("run.failed", reloadForAgent)
  useRealtimeEventSafe("realtime.reconnected", reload)
  const ws = workspaceId ? encodeURIComponent(workspaceId) : ""
  const inventory = useWorkspaceResource<Inventory>(ws ? `/api/v1/agents/${encodeURIComponent(agentId)}/memory?workspace_id=${ws}` : "", revision)
  // "Remember between runs" is a per-agent setting; when it is off the agent
  // saves nothing, so "has not saved anything yet" would mislead.
  const settings = useWorkspaceResource<{ memory_enabled?: boolean }>(ws ? `/api/v1/agents/${encodeURIComponent(agentId)}?workspace_id=${ws}` : "")
  const memoryOff = settings.data?.memory_enabled === false
  // Keep the last good read on screen while a refresh is in flight.
  // Compared by the response object's identity, never by a derived value: a
  // reply without a documents array must not make every render set state.
  const [shown, setShown] = useState<{ url: string; data: Inventory } | null>(null)
  const url = workspaceId ? `${agentId}:${workspaceId}` : ""
  if (inventory.data && (shown?.url !== url || shown.data !== inventory.data)) setShown({ url, data: inventory.data })
  const shownDocs = shown?.url === url ? shown.data?.documents : undefined
  const docs = shown?.url !== url ? null : Array.isArray(shownDocs) ? shownDocs : []
  return { docs, failed: !!inventory.error && !docs, memoryOff, reload }
}

export function AgentMemoryTab({ agentId, workspaceId, onDeleteEntry }: { agentId: string; workspaceId: string | null; onDeleteEntry?: DeleteMemoryEntry }) {
  const agent = useChatAgent()
  const name = agent?.name || "This agent"
  const { docs, failed, memoryOff, reload } = useAgentMemoryDocs(agentId, workspaceId)
  const onDelete = useMemo<DeleteMemoryEntry | undefined>(() => onDeleteEntry && (async (doc, entry) => {
    try {
      await onDeleteEntry(doc, entry)
    } finally {
      // Also after a refusal: a conflict or a vanished entry means the shown note is stale.
      reload()
    }
  }), [onDeleteEntry, reload])
  const agentDocs = docs ? ordered(docs.filter((doc) => doc.scope === "agent")) : []
  const crewDocs = docs ? ordered(docs.filter((doc) => doc.scope === "crew" && !doc.name.startsWith("daily/"))) : []

  if (!workspaceId) return <p className="p-3 text-sm text-muted-foreground">Select a workspace to see this agent’s memory.</p>
  return <div className="space-y-5 p-3 text-xs">
    <section aria-label={`What ${name} remembers`} className="space-y-2">
      <div className="flex items-center justify-between gap-2">
        <h3 className="eyebrow">What {name} remembers</h3>
        {agent?.slug && <Link href={entityHref({ kind: "agent", slug: agent.slug, tab: "memory" })} className="text-micro text-primary hover:underline">Manage memory</Link>}
      </div>
      {failed ? <p role="alert" className="text-muted-foreground">Memory could not be loaded.</p>
        : !docs ? <p role="status" className="text-muted-foreground">Loading memory…</p>
          : memoryOff && !agentDocs.length ? <p className="flex items-center gap-2 text-muted-foreground"><Brain className="size-4" aria-hidden />Memory is off for {name}. Turn on Remember between runs in Manage memory.</p>
            : !agentDocs.length && !crewDocs.length ? <p className="flex items-center gap-2 text-muted-foreground"><Brain className="size-4" aria-hidden />{name} has not saved anything yet.</p>
              : agentDocs.length > 0 && <ul className="space-y-1.5">{agentDocs.map((doc) => <Note key={doc.id} doc={doc} onDelete={onDelete} />)}</ul>}
      {crewDocs.length > 0 && <>
        <h4 className="pt-2 text-micro font-medium uppercase tracking-wider text-muted-foreground">Shared with the crew</h4>
        <ul className="space-y-1.5">{crewDocs.map((doc) => <Note key={doc.id} doc={doc} onDelete={onDelete} />)}</ul>
      </>}
    </section>
    <div className="border-t pt-3"><PreferencesTab agentId={agentId} workspaceId={workspaceId} /></div>
  </div>
}
