import { useRef } from "react"
import { apiFetch } from "@/lib/api-fetch"

// The server can accept a start even when the response never reaches us.
// Keep the key and exact request together until we have a usable receipt.
export function useRoutineStart() {
  const attempt = useRef<{ url: string; body: string; source: string; key: string } | null>(null)
  return async (url: string, payload: { inputs: Record<string, unknown>; fire_at?: string; triggered_via?: string }, source = "") => {
    const body = JSON.stringify(payload)
    const previous = attempt.current
    const current = previous && previous.url === url && previous.body === body && previous.source === source
      ? previous : { url, body, source, key: crypto.randomUUID() }
    attempt.current = current
    const unknown = new Error(payload.fire_at
      ? "We couldn’t confirm the schedule. Try again with the same time and inputs."
      : "We couldn’t confirm the start. The routine may already be running. Retry with the same inputs to check.")
    const headers: Record<string, string> = { "Content-Type": "application/json", "Idempotency-Key": current.key }
    if (!payload.fire_at) headers.Prefer = "respond-async"
    let response: Response
    try {
      response = await apiFetch(url, { method: "POST", headers, body })
    } catch { throw unknown }
    const data = await response.json().catch(() => null)
    if (!response.ok) {
      if (response.status >= 500 || response.status === 408) throw unknown
      throw new Error(data?.error || data?.detail || "The server declined this request.")
    }
    const id = payload.fire_at ? data?.pending_id : data?.run_id
    if (typeof id !== "string" || !id) throw unknown
    if (attempt.current === current) attempt.current = null
    return id
  }
}
