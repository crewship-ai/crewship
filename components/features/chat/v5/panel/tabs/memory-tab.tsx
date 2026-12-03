"use client"

import { useCallback, useRef, useState, type FormEvent } from "react"
import { Plus } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"

import type { DeleteMemoryEntry } from "../../../right-panel-tabs/agent-memory-tab"
import { V5MemoryList } from "./memory-list"
import type { MemoryDocument } from "@/components/features/crews/memory-notes-browser"

/** At most this many characters per entry; the server enforces the same bound. */
export const V5_MEMORY_ENTRY_MAX = 500

export type V5MemoryEntry = { scope: "agent" | "crew"; file: string; entry: string; revision: number; mutation_id: string; idempotent: boolean }

function newOperationId(): string {
  try {
    return `panel-${crypto.randomUUID()}`
  } catch {
    return `panel-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`
  }
}

/**
 * A credential stated in words ("my password is hunter2", "API key: sk-…", "pin=1234"). The same rule as the
 * server's `memoryEntryStatesCredential` (internal/api/memory_user_entry.go); keep the two in step.
 */
const CREDENTIAL_PHRASE = /\b(pass(?:word|code|phrase)|passwd|pin(?:\s+code)?|secret|api[\s_-]?key|access[\s_-]?key|(?:access|auth|bearer|api)?[\s_-]?token)\s*(?:is\b|was\b|:|=)\s*["'“]?([^\s"'”,;.]+)/gi
const CREDENTIAL_VALUE_WORDS = new Set(["a", "an", "the", "not", "valid", "invalid", "expired", "required", "missing", "set", "stored", "saved", "kept", "in", "on", "rotated", "changed", "empty", "needed", "wrong", "correct", "to", "that"])

export function statesCredential(text: string): boolean {
  for (const match of text.matchAll(CREDENTIAL_PHRASE)) {
    if (!CREDENTIAL_VALUE_WORDS.has(match[2].toLowerCase())) return true
  }
  return false
}

/** Why the server refused, in words for the person who typed the entry. */
export function memoryEntryError(status: number, body: { error?: string; message?: string; kind?: string } | null): string {
  switch (status) {
    case 400: return body?.error || "This entry can't be saved."
    case 403: return "You don't have permission to add to this agent's memory."
    case 404: return "This agent is no longer available."
    case 409: return body?.error || "The memory changed meanwhile. Try again."
    case 413: return `Keep the entry under ${V5_MEMORY_ENTRY_MAX} characters.`
    case 422: return body?.kind === "scrubber" ? "This looks like a password or key. Memory doesn't store secrets."
      : body?.kind === "cap" ? "The agent's memory is full. Remove something in Manage memory first."
        : "Memory refused this entry."
    default: return "Memory couldn't be saved. Try again."
  }
}

/** POST one entry. Resolves with the stored entry after a 201, throws an Error with a readable message otherwise. */
export async function addMemoryEntry({ agentId, workspaceId, text, operationId }: { agentId: string; workspaceId: string; text: string; operationId: string }): Promise<V5MemoryEntry> {
  const response = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/memory/entries?workspace_id=${encodeURIComponent(workspaceId)}`, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ operation_id: operationId, text, scope: "agent" }),
  })
  const body = await response.json().catch(() => null)
  if (response.status !== 201) throw new Error(memoryEntryError(response.status, body))
  return body as V5MemoryEntry
}

/** Why a delete was refused, in words for the person. */
export function memoryDeleteError(status: number, body: { error?: string; code?: string } | null): string {
  switch (status) {
    case 403: return "You don't have permission to change this agent's memory."
    case 404: return body?.code === "memory_entry_not_found" ? "This entry is no longer in memory." : "This agent is no longer available."
    case 409: return "The memory changed meanwhile. It has been reloaded; try again."
    default: return "The entry couldn't be deleted. Try again."
  }
}

/** DELETE one entry (P8). Resolves after a 200, throws an Error with a readable message otherwise. */
export async function deleteMemoryEntry({ agentId, workspaceId, doc, entry, operationId }: { agentId: string; workspaceId: string; doc: Pick<MemoryDocument, "scope" | "revision">; entry: string; operationId: string }): Promise<V5MemoryEntry> {
  const response = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/memory/entries?workspace_id=${encodeURIComponent(workspaceId)}`, {
    method: "DELETE", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ operation_id: operationId, entry, scope: doc.scope === "crew" ? "crew" : "agent", ...(doc.revision ? { expected_sha256: doc.revision } : {}) }),
  })
  const body = await response.json().catch(() => null)
  if (response.status !== 200) throw new Error(memoryDeleteError(response.status, body))
  return body as V5MemoryEntry
}

/**
 * P8: what the agent remembers (agent and crew notes), an input to add an entry (Enter saves; the entry shows
 * only after the server stored it) and the viewer's own preferences, which can be changed and forgotten here.
 */
export function V5MemoryTab({ agentId, workspaceId }: { agentId: string; workspaceId: string | null }) {
  const [text, setText] = useState("")
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [added, setAdded] = useState<V5MemoryEntry[]>([])
  // One operation id per typed entry: a retry of the same text after a lost reply stays one entry.
  const operation = useRef<{ text: string; id: string } | null>(null)

  const onDeleteEntry = useCallback<DeleteMemoryEntry>(async (doc, entry) => {
    if (!workspaceId) throw new Error("The entry couldn't be deleted: no workspace is open. Reload the page and try again.")
    await deleteMemoryEntry({ agentId, workspaceId, doc, entry, operationId: newOperationId() })
    setAdded((list) => list.filter((e) => e.entry !== entry))
  }, [agentId, workspaceId])

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    const value = text.trim()
    if (!workspaceId || !value || pending) return
    if (value.length > V5_MEMORY_ENTRY_MAX) {
      setError(`Keep the entry under ${V5_MEMORY_ENTRY_MAX} characters.`)
      return
    }
    // A credential said in words never leaves the browser; the server refuses it too.
    if (statesCredential(value)) {
      setError(memoryEntryError(422, { kind: "scrubber" }))
      return
    }
    if (operation.current?.text !== value) operation.current = { text: value, id: newOperationId() }
    setPending(true)
    setError(null)
    try {
      const stored = await addMemoryEntry({ agentId, workspaceId, text: value, operationId: operation.current.id })
      operation.current = null
      setText("")
      setAdded((list) => stored.idempotent && list.some((e) => e.mutation_id === stored.mutation_id) ? list : [stored, ...list])
    } catch (err) {
      setError(err instanceof Error ? err.message : "Memory couldn't be saved. Try again.")
    } finally {
      setPending(false)
    }
  }

  return <div>
    {workspaceId && <form onSubmit={submit} className="space-y-1.5 border-b p-3" aria-label="Add to memory">
      <label htmlFor="v5-memory-add" className="eyebrow block">Add to memory</label>
      <div className="flex items-center gap-1.5">
        <input
          id="v5-memory-add"
          value={text}
          onChange={(e) => { setText(e.target.value); if (error) setError(null) }}
          maxLength={V5_MEMORY_ENTRY_MAX}
          placeholder="Something the agent should remember"
          disabled={pending}
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? "v5-memory-add-error" : undefined}
          className="min-h-9 coarse:min-h-[44px] min-w-0 flex-1 rounded-md border bg-background px-2 text-body outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60"
        />
        <button type="submit" disabled={pending || !text.trim()} aria-label="Add"
          className="inline-flex size-9 coarse:size-[44px] shrink-0 items-center justify-center rounded-md border text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50">
          {pending ? <Spinner className="size-4" /> : <Plus className="size-4" aria-hidden />}
        </button>
      </div>
      {error && <p id="v5-memory-add-error" role="alert" className="text-label text-destructive">{error}</p>}
      {added.length > 0 && <section aria-labelledby="v5-memory-added" className="pt-1.5">
        <h3 id="v5-memory-added" className="mb-1 text-micro font-semibold uppercase tracking-[0.04em] text-muted-foreground">Added just now</h3>
        <ul aria-label="Added just now" className="space-y-1">
          {added.map((e) => <li key={e.mutation_id} className="rounded-md bg-muted/50 px-2 py-1 text-label">{e.entry}</li>)}
        </ul>
      </section>}
    </form>}
    <V5MemoryList agentId={agentId} workspaceId={workspaceId} onDeleteEntry={onDeleteEntry} addedNow={added.length} />
  </div>
}
