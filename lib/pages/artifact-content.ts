import { apiFetch } from "@/lib/api-fetch"

/*
 * Who may add content to an App (internal/api/pages_artifact_content.go), and
 * the card with which an agent asks for it. The server owns the texts, the
 * list of pages and every decision; this only reads its answers.
 */

/** A page to choose, with every list of it that Allow covers. */
export interface ContentPage { id: string; name: string; collections: { collection: string; label: string }[] }
export interface ContentRequest {
  id: string
  state: "pending" | "allowed" | "declined"
  title: string
  text: string
  /** Why it cannot be allowed; empty when it can. */
  blocked: string
  pages: ContentPage[]
  page: { id: string; name: string } | null
  /** The agent may add to the chosen page now; a permission given here can have ended since. */
  active: boolean
  continues: boolean
}
export interface ContentAccess {
  agents: { agentId: string; name: string; blocked: boolean }[]
  ended: { agentId: string; name: string; reason: string; owner: string }[]
}

export class ContentError extends Error {
  constructor(message: string, readonly status: number) { super(message) }
}

const isRecord = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)
const text = (value: unknown) => typeof value === "string" ? value : ""
const records = (value: unknown) => Array.isArray(value) ? value.filter(isRecord) : []
const unexpected = () => new ContentError("The server did not answer as expected.", 502)

async function read(path: string, init?: RequestInit): Promise<Record<string, unknown>> {
  const response = await apiFetch(path, { cache: "no-store", ...init })
  const body: unknown = await response.json().catch(() => null)
  if (response.ok && isRecord(body)) return body
  if (response.ok) throw unexpected()
  throw new ContentError(isRecord(body) ? text(body.error) : "", response.status)
}

const page = (value: Record<string, unknown>) => ({ id: text(value.id), name: text(value.name) })

function requestOf(body: Record<string, unknown>): ContentRequest {
  const state = body.state
  if (state !== "pending" && state !== "allowed" && state !== "declined") throw unexpected()
  return {
    id: text(body.id), state, title: text(body.title), text: text(body.text), blocked: text(body.blocked),
    pages: records(body.pages).map(value => ({ ...page(value), collections: records(value.collections).map(c => ({ collection: text(c.collection), label: text(c.label) })) })),
    page: isRecord(body.page) ? page(body.page) : null, active: body.active === true, continues: body.continues === true,
  }
}

export interface ContentRequestPlace { workspaceId: string; agentId: string; chatId: string; requestId: string }
const requestPath = (at: ContentRequestPlace) =>
  `/api/v1/agents/${encodeURIComponent(at.agentId)}/chats/${encodeURIComponent(at.chatId)}/content-requests/${encodeURIComponent(at.requestId)}?${new URLSearchParams({ workspace_id: at.workspaceId })}`

export const readContentRequest = async (at: ContentRequestPlace, signal?: AbortSignal) => requestOf(await read(requestPath(at), { signal }))
/** Allows adding to the lists shown for one page, or declines when no page is given. */
export const answerContentRequest = async (at: ContentRequestPlace, chosen: ContentPage | null) => requestOf(await read(requestPath(at), {
  method: "POST", headers: { "Content-Type": "application/json" },
  body: JSON.stringify(chosen ? { decision: "allow", page_id: chosen.id, collections: chosen.collections.map(c => c.collection) } : { decision: "decline" }),
}))

function accessOf(body: Record<string, unknown>): ContentAccess {
  return {
    agents: records(body.agents).map(a => ({ agentId: text(a.agent_id), name: text(a.name), blocked: a.blocked === true })),
    ended: records(body.ended).map(a => ({ agentId: text(a.agent_id), name: text(a.name), reason: text(a.reason), owner: text(a.owner) })),
  }
}
const accessPath = (workspaceId: string, slug: string, agentId?: string) =>
  `/api/v1/pages/${encodeURIComponent(slug)}/artifact/content-access?${new URLSearchParams({ workspace_id: workspaceId, ...(agentId ? { agent_id: agentId } : {}) })}`

export const readContentAccess = async (workspaceId: string, slug: string, signal?: AbortSignal) => accessOf(await read(accessPath(workspaceId, slug), { signal }))
export const endContentAccess = async (workspaceId: string, slug: string, agentId: string) => accessOf(await read(accessPath(workspaceId, slug, agentId), { method: "DELETE" }))
