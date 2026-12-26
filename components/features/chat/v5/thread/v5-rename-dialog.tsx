"use client"

import { writeResponse } from "@/lib/uncertain-write"
import { useEffect, useState } from "react"
import { Pencil } from "lucide-react"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader, CreateSurfaceTitleInput } from "@/components/layout/create-surface"
import { apiFetch } from "@/lib/api-fetch"

/** Same cap as the server (`chatTitleMaxRunes`). */
const MAX_TITLE = 200

/**
 * Rename the session (More → Rename): the plain PATCH the sidebar's auto
 * title already uses. On success the caller refreshes the list.
 */
export function V5RenameDialog({ open, onOpenChange, agentId, sessionId, workspaceId, currentTitle, onRenamed }: {
  open: boolean
  onOpenChange: (open: boolean) => void
  agentId: string
  sessionId: string
  workspaceId?: string
  currentTitle?: string | null
  onRenamed?: (title: string) => void
}) {
  const [title, setTitle] = useState(currentTitle ?? "")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  useEffect(() => {
    if (open) { setTitle(currentTitle ?? ""); setError(null) }
  }, [open, currentTitle])

  const next = title.trim()
  const canSave = next.length > 0 && [...next].length <= MAX_TITLE && next !== (currentTitle ?? "").trim() && !busy

  const save = async () => {
    if (!canSave) return
    setBusy(true)
    setError(null)
    try {
      const query = workspaceId ? `?workspace_id=${encodeURIComponent(workspaceId)}` : ""
      const res = await writeResponse(apiFetch(`/api/v1/agents/${agentId}/chats/${encodeURIComponent(sessionId)}${query}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ title: next }),
      }))
      if (!res) {
        setError("We couldn’t confirm the name. Check the session list before trying again.")
        const chats = await apiFetch(`/api/v1/agents/${agentId}/chats${query}`, { cache: "no-store" })
          .then(r => r.ok ? r.json() : null).catch(() => null)
        if (Array.isArray(chats) && chats.some(chat => chat?.id === sessionId && chat.title === next)) {
          onRenamed?.(next)
          onOpenChange(false)
        }
        return
      }
      if (!res.ok) throw new Error(String(res.status))
      onRenamed?.(next)
      onOpenChange(false)
    } catch {
      setError("The name could not be saved. Try again.")
    } finally {
      setBusy(false)
    }
  }

  return (
    <CreateSurface open={open} onOpenChange={onOpenChange} size="sm" onSubmit={() => void save()} dirty={next !== (currentTitle ?? "").trim()} discardLabel="Discard the new name?">
      <CreateSurfaceHeader icon={Pencil} title="Rename session" onClose={() => onOpenChange(false)} />
      <CreateSurfaceBody>
        <CreateSurfaceTitleInput
          aria-label="Session name"
          placeholder="Session name"
          value={title}
          maxLength={MAX_TITLE}
          autoFocus
          onChange={(e) => setTitle(e.target.value)}
          onKeyDown={(e) => { if (e.key === "Enter" && !e.nativeEvent.isComposing) { e.preventDefault(); void save() } }}
        />
        {error && <p role="alert" className="mt-2 text-label text-destructive">{error}</p>}
      </CreateSurfaceBody>
      <CreateSurfaceFooter onCancel={() => onOpenChange(false)} primaryLabel="Rename" onPrimary={() => void save()} primaryDisabled={!canSave} busy={busy} />
    </CreateSurface>
  )
}
