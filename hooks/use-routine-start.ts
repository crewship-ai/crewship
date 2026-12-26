import { apiFetch } from "@/lib/api-fetch"
import { beginRoutineAttempt } from "@/lib/routine-attempts"
import { useSessionSafe } from "@/hooks/use-auth"
import { askConfirm } from "@/components/ui/confirm-host"

type StartPayload = { inputs: Record<string, unknown>; fire_at?: string; pinned_version?: number; triggered_via?: string }

export function useRoutineStart() {
  const { data: session } = useSessionSafe()
  return async (url: string, payload: StartPayload, source = "", resolve?: () => void | Promise<void>) => {
    const body = JSON.stringify(payload)
    const reserve = () => beginRoutineAttempt(session?.user.id, url, source, body, !!payload.fire_at && Date.parse(payload.fire_at) <= Date.now())
    let attempt = await reserve()
    const resolveInbox = async () => {
      try { await resolve?.() } catch {
        throw new Error("The routine was accepted. Retry to mark this Inbox item resolved.")
      }
      attempt.finish()
    }
    if (resolve && attempt.accepted) {
      await resolveInbox()
      return { kind: "resolved" } as const
    }
    const unknown = new Error(payload.fire_at
      ? "We couldn’t confirm the schedule. Try again with the same time and inputs."
      : "We couldn’t confirm the start. The routine may already be running. Retry with the same inputs to check.")
    const submit = async () => {
      const headers: Record<string, string> = { "Content-Type": "application/json", "Idempotency-Key": attempt.key }
      if (!payload.fire_at) headers.Prefer = "respond-async"
      let response: Response
      try { response = await apiFetch(url, { method: "POST", headers, body }) } catch { throw unknown }
      const data = await response.json().catch(() => null)
      return { response, data }
    }
    let { response, data } = await submit()
    if (response.status === 409 && data?.pending_status) {
      if (!await askConfirm({ title: "This start has ended", description: "Start the routine again with a new request ID?", confirmLabel: "Start again", cancelLabel: "Cancel" })) {
        throw new Error("The previous start has ended.")
      }
      attempt.finish()
      attempt = await reserve()
      ;({ response, data } = await submit())
    }
    if (!response.ok) {
      if (response.status >= 500 || response.status === 408) throw unknown
      throw new Error(data?.error || data?.detail || "The server declined this request.")
    }
    if (data?.status === "UNKNOWN") throw new Error("The server can’t confirm the outcome. Check Activity before starting again.")
    const run = typeof data?.run_id === "string" && data.run_id
    const pending = typeof data?.pending_id === "string" && data.pending_id
    if (!run && !pending) throw unknown
    if (resolve) {
      attempt.remember(run || pending)
      await resolveInbox()
    } else attempt.finish()
    const receipt = response.headers?.get("Idempotency-Replayed") === "true" || data.status === "DEDUPED"
      ? { replayed: true as const } : {}
    if (run) return { kind: "run", id: run as string, ...receipt } as const
    return { kind: data.queued ? "queued" : "scheduled", id: pending as string, ...receipt } as const
  }
}
