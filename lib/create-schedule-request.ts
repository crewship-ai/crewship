import type { PipelineSchedule, ScheduleSaveBody } from "@/hooks/use-pipeline-schedules"
import { apiFetch } from "@/lib/api-fetch"
import { toApiError } from "@/lib/api-error"
import { beginRoutineAttempt } from "@/lib/routine-attempts"

export async function createScheduleRequest(userId: string | undefined, workspaceId: string, body: ScheduleSaveBody): Promise<PipelineSchedule & { replayed?: true }> {
  const url = `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipeline-schedules`
  const payload = JSON.stringify(body)
  const attempt = await beginRoutineAttempt(userId, url, "create-schedule", payload)
  const unknown = new Error("The schedule may already exist. Retry with the same settings to check.")
  const res = await apiFetch(url, {
    method: "POST",
    headers: { "content-type": "application/json", "Idempotency-Key": attempt.key },
    body: payload,
  }).catch(() => { throw unknown })
  if (!res.ok) {
    if (res.status >= 500 || res.status === 408) throw unknown
    throw await toApiError(res, `create schedule failed: HTTP ${res.status}`)
  }
  const out = await res.json().catch(() => null)
  if (typeof out?.id !== "string" || !out.id) throw unknown
  attempt.finish()
  return res.headers?.get("Idempotency-Replayed") === "true" ? { ...out, replayed: true } : out
}
