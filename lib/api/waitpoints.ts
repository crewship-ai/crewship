import type { DecisionAnswer, DecisionForm } from "@/lib/decision-form"
import { apiFetch } from "@/lib/api-fetch"
import { readQueuePaused } from "@/lib/approval-outcome"

// waitpointDecide — POSTs the explicit boolean to the workspace-scoped
// approve endpoint. The handler treats an absent `approved` field as
// false, so callers MUST send the field even on Deny. Originally
// inlined inside inbox-list.tsx; lifted here so the trace canvas can
// share the same helper.
// The failure shape carries the HTTP status when there was one so
// callers can distinguish "somebody already decided this" (409/410-
// style) from a genuine failure and recover gracefully. Absent on
// transport-level errors.
export async function waitpointDecide(
  workspaceID: string,
  token: string,
  approved: boolean,
  answer?: DecisionAnswer,
): Promise<{ ok: true; queuePaused?: boolean } | { ok: false; error: string; status?: number }> {
  try {
    const res = await apiFetch(
      `/api/v1/workspaces/${encodeURIComponent(workspaceID)}/pipelines/waitpoints/${encodeURIComponent(token)}/approve`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ approved, ...answer }),
      },
    )
    if (!res.ok) {
      const body = (await res.json().catch(() => null)) as { error?: string } | null
      return {
        ok: false,
        error: body?.error ?? `Decide failed (${res.status})`,
        status: res.status,
      }
    }
    return { ok: true, queuePaused: await readQueuePaused(res) }
  } catch (e) {
    return { ok: false, error: e instanceof Error ? e.message : String(e) }
  }
}

// Pending waitpoint shape returned by GET
// /api/v1/workspaces/{ws}/pipelines/waitpoints. The list is
// workspace-wide; callers filter by pipeline_run_id when they want
// "waitpoints for this run".
export interface PendingWaitpoint {
  decision_form?: DecisionForm
  inbox_item_id?: string
  token: string
  pipeline_run_id: string
  step_id: string
  kind: string
  prompt: string
  /** The viewer may neither read the run nor decide, so the text is left out. */
  prompt_withheld?: boolean
  invoking_crew_id?: string
  timeout_at: string
  created_at: string
}

export async function listPendingWaitpoints(workspaceID: string): Promise<PendingWaitpoint[]> {
  const res = await apiFetch(
    `/api/v1/workspaces/${encodeURIComponent(workspaceID)}/pipelines/waitpoints`,
  )
  if (!res.ok) return []
  const data: unknown = await res.json()
  return Array.isArray(data) ? (data as PendingWaitpoint[]) : []
}

/**
 * The decide endpoint's "somebody beat you to it" answers: a 409/410-style
 * conflict, or the canonical error string for callers that did not get a
 * status (transport wrappers, older servers).
 *
 * Both surfaces that can decide a waitpoint — the activity trace and the inbox
 * — must treat this as a graceful resolution rather than a failure. A red
 * "already decided or expired" toast for a gate someone else approved is an
 * error message about success, and it made the buttons look broken.
 */
export function isAlreadyDecidedError(status: number | undefined, error: string): boolean {
  if (status === 409 || status === 410) return true
  return /already decided|expired/i.test(error)
}
