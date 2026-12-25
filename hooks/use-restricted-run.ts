import { useCallback, useEffect, useEffectEvent, useState } from "react"
import { guestReceiptKey } from "@/lib/routine-attempts"
import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { useSessionSafe } from "@/hooks/use-auth"

interface Result { run_id: string; status: string; step_outputs: Record<string, string> }
const active = (status?: string) => !!status && ["SCHEDULED", "IN_PROGRESS", "DEDUPED", "pending", "running"].includes(status)

export function useRestrictedRun(workspaceId: string, scope: string, onDenied: () => void) {
  const { data } = useSessionSafe()
  const denied = useEffectEvent(onDenied)
  const key = data?.user.id ? guestReceiptKey(data.user.id, workspaceId, scope) : null
  const [run, setRun] = useState<Result | null>(null)
  const [interrupted, setInterrupted] = useState(false)
  const runId = run?.run_id
  const pending = active(run?.status)

  const clear = useCallback(() => {
    setRun(null)
    setInterrupted(false)
  }, [])

  const forget = useCallback((id: string) => {
    if (!key) return
    try {
      if (JSON.parse(localStorage.getItem(key) ?? "null")?.id === id) localStorage.removeItem(key)
    } catch { /* Storage is optional. */ }
  }, [key])

  // Only restore after the current catalog confirms the same selection.
  // Never persist inputs, request bodies or results.
  const restore = (allowed: (selection: string) => boolean) => {
    if (!key || run) return
    try {
      const saved = JSON.parse(localStorage.getItem(key) ?? "null")
      if (saved && !(saved.expires > Date.now())) { localStorage.removeItem(key); return }
      if (!saved || typeof saved.selection !== "string" || !allowed(saved.selection)) return
      const id = saved.id
      if (typeof id !== "string" || !requireApiPathSegment(id)) return
      setRun({ run_id: id, status: "pending", step_outputs: {} })
      return saved.selection as string
    } catch { return }
  }

  const accept = (selection: string, result: Result) => {
    const id = result.run_id
    if (typeof id !== "string" || !requireApiPathSegment(id) || !result.status) throw new TypeError()
    if (key && active(result.status)) {
      try { localStorage.setItem(key, JSON.stringify({ selection, id, expires: Date.now() + 86400000 })) } catch { /* Keep polling in memory. */ }
    }
    setRun(result)
  }

  useEffect(() => {
    if (!runId || !pending || interrupted) return
    const controller = new AbortController()
    const { signal } = controller
    let timer: ReturnType<typeof setTimeout>
    const poll = async () => {
      try {
        const response = await apiFetch(`/api/v1/workspaces/${requireApiPathSegment(workspaceId)}/restricted-routine-runs/${requireApiPathSegment(runId)}`, { signal, cache: "no-store" })
        if (signal.aborted) return
        if ([403, 404, 410].includes(response.status)) {
          forget(runId)
          setRun(null)
          denied()
          return
        }
        if (!response.ok) throw new Error()
        const body = await response.json() as Result
        if (signal.aborted) return
        if (body.run_id !== runId || !body.status) throw new Error()
        setRun({ ...body, step_outputs: body.step_outputs ?? {} })
        if (active(body.status)) timer = setTimeout(poll, 1000)
        else forget(runId)
      } catch {
        if (signal.aborted) return
        setRun(previous => previous && { ...previous, step_outputs: {} })
        setInterrupted(true)
      }
    }
    timer = setTimeout(poll, 300)
    return () => { controller.abort(); clearTimeout(timer) }
  }, [workspaceId, runId, pending, interrupted, forget])

  return { user: data?.user.id, run, pending, interrupted, accept, restore, clear, check: () => setInterrupted(false) }
}
