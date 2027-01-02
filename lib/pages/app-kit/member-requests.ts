import { apiFetch, AUTH_EVENT } from "@/lib/api-fetch"
import type { FormBlock } from "./check"
import { answer, forgetDrafts, writtenIn, type Draft, type FormProblem, type Removed, type Sent } from "./form"
import type { AppLanguage } from "./language"
import type { TaskSet } from "./tasks"

/* What a signed-in member changes in an App, asked for with their own session. */

/** Where the member stands: the App on screen and who is looking at it. */
export interface MemberPlace { user: string; workspaceId: string; pageId: string; version: number }

if (typeof window !== "undefined") window.addEventListener(AUTH_EVENT, forgetDrafts)

const isRecord = (value: unknown): value is Record<string, unknown> => value !== null && typeof value === "object" && !Array.isArray(value)

async function ask(address: string, init: RequestInit): Promise<{ status: number; body: Record<string, unknown> }> {
  try {
    const response = await apiFetch(address, { cache: "no-store", ...init })
    const body: unknown = await response.json().catch(() => null)
    return { status: response.status, body: isRecord(body) ? body : {} }
  } catch {
    return { status: 0, body: {} }
  }
}

export async function sendForm(place: MemberPlace, block: FormBlock, draft: Draft, lang: AppLanguage): Promise<Sent> {
  const values = Object.fromEntries(block.fields.map(field => [field.name, answer(field, writtenIn(draft, field), lang)]))
  const { status, body } = await ask(`/api/v1/pages/${encodeURIComponent("@" + place.pageId)}/artifact/forms/${encodeURIComponent(block.id)}?${new URLSearchParams({ workspace_id: place.workspaceId })}`, {
    // An answer that is undefined is left out.
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ version: place.version, key: draft.key, values }),
  })
  if (status === 200 && typeof body.id === "string") return { saved: true }
  const no = (reason: Exclude<Sent, { saved: true }>["reason"], problems: FormProblem[] = []): Sent => ({ saved: false, reason, problems })
  if (body.code === "form_invalid" && Array.isArray(body.problems)) {
    const problems = body.problems.filter(isRecord).map(problem => ({ field: String(problem.field ?? ""), code: String(problem.code ?? ""), limit: typeof problem.limit === "number" ? problem.limit : undefined }))
    if (problems.some(problem => problem.code === "empty")) return no("empty")
    return problems.some(problem => block.fields.some(field => field.name === problem.field)) ? no("answers", problems) : no("changed")
  }
  if (status === 409) return no("changed")
  if (status === 429) return no("wait")
  if (body.code === "form_too_long") return no("long")
  if (status === 413 || status === 507) return no("full")
  if (status === 400 || status === 401 || status === 403 || status === 404) return no("denied")
  return no("unknown")
}

export async function removeEntry(place: MemberPlace, collection: string, entry: { id: string; version: number }): Promise<Removed> {
  const query = new URLSearchParams({ workspace_id: place.workspaceId, version: String(place.version), if_version: String(entry.version) })
  const { status, body } = await ask(`/api/v1/pages/${encodeURIComponent("@" + place.pageId)}/artifact/data/${encodeURIComponent(collection)}/${encodeURIComponent(entry.id)}?${query}`, { method: "DELETE" })
  if (status === 200) return "removed"
  return status !== 409 ? "failed" : body.code === "artifact_data_refreshing" ? "refreshing" : body.code === "artifact_version_conflict" ? "version" : "changed"
}

/** Ticks a task off, or on again. Asking twice for the same is one change, so it can always be tried again. */
export async function setTask(place: MemberPlace, block: string, task: string, done: boolean): Promise<TaskSet> {
  let status = 0
  try {
    const query = new URLSearchParams({ workspace_id: place.workspaceId })
    status = (await apiFetch(`/api/v1/pages/${encodeURIComponent("@" + place.pageId)}/artifact/tasks/${encodeURIComponent(block)}/${encodeURIComponent(task)}?${query}`, {
      method: "PUT", cache: "no-store", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ version: place.version, done }),
    })).status
  } catch { /* The answer was lost. */ }
  switch (status) {
    case 200: return "saved"
    case 409: return "changed"
    case 404: return "gone"
    case 429: return "wait"
    case 413: case 507: return "full"
    case 400: case 401: case 403: return "denied"
    default: return "unknown"
  }
}
