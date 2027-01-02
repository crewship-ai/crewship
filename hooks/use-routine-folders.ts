"use client"

import { createdUnseen, readAnswer, writeResponse } from "@/lib/uncertain-write"
import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"

// Routine folders (ODCH-RT-01): GET/POST/PATCH/DELETE .../pipeline-folders and
// POST .../pipeline-folders/move. A folder only organises the panel. A folder
// may carry an icon and sit inside another (#3768, the folder's own menu).

export interface RoutineFolder {
  id: string
  name: string
  color?: string
  icon?: string
  parent_id?: string
  routine_count: number
}

/** PATCH body: an omitted field is kept; "" clears icon or colour; parent_id null moves to the top. */
export interface RoutineFolderPatch {
  name?: string
  icon?: string
  color?: string
  parent_id?: string | null
}

export interface RoutineFolders {
  folders: RoutineFolder[]
  /** The folders could not be read; `folders` holds what was read before, if anything. */
  error: string | null
  byId: ReadonlyMap<string, { id: string; name: string }>
  refresh: () => Promise<void>
  /** Resolves to an error message, or to the new folder's id. A parent makes it a subfolder.
   *  Rejects with UnconfirmedWrite when a folder was made and its id is not known. */
  create: (name: string, parentId?: string | null) => Promise<string | { id: string }>
  /** Rename, recolour, change the icon or move a folder; resolves to an error message or null. */
  update: (id: string, patch: RoutineFolderPatch) => Promise<string | null>
  /** Delete a folder (its routines become unfiled, its subfolders move up); resolves to an error message or null. */
  remove: (id: string) => Promise<string | null>
  /** Files routines in a folder, or out of any with folderId null; resolves to an error message or null. */
  move: (slugs: string[], folderId: string | null) => Promise<string | null>
}

async function failure(res: Response, fallback: string): Promise<string> {
  try {
    const body = (await res.json()) as { error?: string; detail?: string }
    return body.error || body.detail || fallback
  } catch {
    return fallback
  }
}

export function useRoutineFolders(workspaceId: string, onMoved?: () => void): RoutineFolders {
  const [folders, setFolders] = useState<RoutineFolder[]>([])
  const base = `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipeline-folders`

  const [error, setError] = useState<string | null>(null)
  // The newest request, and the workspace it may still answer for.
  const req = useRef(0)
  const active = useRef<string | null>(null)

  const refresh = useCallback(async () => {
    if (active.current !== base) return
    const id = ++req.current
    try {
      const res = await apiFetch(base)
      if (id !== req.current) return
      if (!res.ok) {
        if (res.status === 401 || res.status === 403 || res.status === 404) setFolders([])
        throw new Error(`folders: ${res.status}`)
      }
      const list = listAnswer<RoutineFolder>(await res.json(), "folders")
      if (id !== req.current) return
      setFolders(list)
      setError(null)
    } catch (e) {
      if (id === req.current) setError(e instanceof Error ? e.message : String(e))
    }
  }, [base])

  useEffect(() => {
    active.current = base
    setFolders([])
    setError(null)
    void refresh()
    return () => {
      active.current = null
      req.current++
    }
  }, [refresh, base])

  const create = useCallback(
    async (name: string, parentId?: string | null) => {
      const body = parentId ? { name, parent_id: parentId } : { name }
      const res = await apiFetch(base, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) })
      if (!res.ok) return failure(res, "Could not create the folder")
      const made = await readAnswer<{ id?: string }>(res)
      await refresh()
      if (!made?.id) throw createdUnseen("folder", "the folder list")
      return { id: made.id }
    },
    [base, refresh],
  )

  const move = useCallback(
    async (slugs: string[], folderId: string | null) => {
      const res = await apiFetch(`${base}/move`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ slugs, folder_id: folderId }),
      })
      if (!res.ok) return failure(res, "Could not move the routines")
      await refresh()
      onMoved?.()
      return null
    },
    [base, refresh, onMoved],
  )

  const update = useCallback(
    async (id: string, patch: RoutineFolderPatch) => {
      const res = await writeResponse(apiFetch(`${base}/${encodeURIComponent(id)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(patch),
      }))
      if (!res) {
        await refresh()
        return "We couldn’t confirm the change. Check the folder list."
      }
      if (!res.ok) return failure(res, "Could not save the folder")
      await refresh()
      return null
    },
    [base, refresh],
  )

  const remove = useCallback(
    async (id: string) => {
      const res = await apiFetch(`${base}/${encodeURIComponent(id)}`, { method: "DELETE" })
      if (!res.ok) return failure(res, "Could not delete the folder")
      await refresh()
      // Its routines are unfiled now: the routine list carries folder_id.
      onMoved?.()
      return null
    },
    [base, refresh, onMoved],
  )

  const byId = useMemo(() => new Map(folders.map((f) => [f.id, { id: f.id, name: f.name }])), [folders])
  return { folders, error, byId, refresh, create, move, update, remove }
}
