/*
 * Everything the page of a client asks the server for. It deliberately does
 * not use apiFetch: that is the signed-in member's client, which sends a
 * person without an account to /login. The cookie of the link is HttpOnly and
 * works only under /api/v1/client/<id>/.
 */

import type { SavedAnswers } from "@/lib/pages/app-kit/answers"

export interface ClientAppInfo {
  name: string
  /** Not told to anyone who came by a public link. */
  shared_by?: string
  release: number
  version: number
  files: { path: string; content: string; media_type: string }[]
  attachments: { path: string; sha256: string; size: number; media_type: string; inline: boolean; url: string }[]
  /** The PDFs of DXF drawings the owner approved, by the path of the drawing. That file is in `attachments` only when the owner gives it out. */
  drawings?: { path: string; sha256: string; size: number; missing?: unknown; unchecked_dimensions?: unknown; url: string }[]
  forms: string[]
  /** `public`: anyone with the link. Such a reader has no name, no forms, no messages and no sign-in. */
  viewer: { kind: "client" | "public"; name: string; can_answer: boolean }
  /** A public link has no end. */
  expires_at?: string
}

export interface ClientData {
  release: number
  collections: { collection: string; documents: { id: string; value: Record<string, unknown>; done_in?: string[]; author?: { name: string; kind: "member" }
    /** Read by entryPhotos. Both copies also have a `url`. */
    photos?: unknown }[] }[]
}

/** What the server found wrong with answers. */
export type ClientProblem = { field: string; code: string; limit?: number }

/** status 0: the server was not reached. code is the server's own word for a refusal. */
export type Answer<T> = { ok: true; body: T } | { ok: false; status: number; code: string; problems?: ClientProblem[]
  /** With a link that does not work: whether this server can mail a new one. The same for every link. */
  byEmail?: boolean }

async function ask<T>(path: string, init: RequestInit = {}): Promise<Answer<T>> {
  try {
    // eslint-disable-next-line no-restricted-syntax -- a client has no member session to refresh
    const response = await fetch(`/api/v1/client/${path}`, {
      // A sign-in page of a proxy in front of the server is no answer.
      cache: "no-store", credentials: "same-origin", redirect: "error", referrerPolicy: "no-referrer", ...init,
    })
    const body: unknown = await response.json().catch(() => null)
    if (response.ok) return body === null ? { ok: false, status: 0, code: "" } : { ok: true, body: body as T }
    const code = typeof body === "object" && body !== null && "code" in body ? String(body.code) : ""
    const problems = typeof body === "object" && body !== null && "problems" in body && Array.isArray(body.problems) ? body.problems as ClientProblem[] : undefined
    const byEmail = typeof body === "object" && body !== null && "new_link_by_email" in body ? body.new_link_by_email === true : undefined
    return { ok: false, status: response.status, code, problems, ...(byEmail !== undefined && { byEmail }) }
  } catch {
    return { ok: false, status: 0, code: "" }
  }
}

const write = <T>(method: "POST" | "PUT", path: string, body: unknown, leaving = false) => {
  const text = JSON.stringify(body)
  // Browsers take at most 64 KiB from a page that is going away, and refuse more outright.
  return ask<T>(path, { method, headers: { "Content-Type": "application/json", "X-Crewship-Client": "1" }, body: text, keepalive: leaving && new TextEncoder().encode(text).length < 60_000 })
}
const post = <T>(path: string, body: unknown) => write<T>("POST", path, body)

export const openLink = (id: string, token: string, code: string) => post<{ opened: boolean }>(`${id}/open`, { token, code })
export const closeLink = (id: string) => post<{ closed: boolean }>(`${id}/close`, {})
export const readApp = (id: string) => ask<ClientAppInfo>(`${id}/app`)
export const readData = (id: string) => ask<ClientData>(`${id}/data`)
export const askForLink = (id: string | null, email: string) => post<{ accepted: boolean }>("links", { id: id ?? "", email })

export interface AnswersBody { release: number; revision: number; values: Record<string, unknown>; key?: string }
const formPath = (id: string, form: string) => `${id}/forms/${encodeURIComponent(form)}`
export const readAnswers = (id: string, form: string) => ask<SavedAnswers>(formPath(id, form))
export const saveAnswers = (id: string, form: string, body: AnswersBody, leaving: boolean) => write<SavedAnswers>("PUT", formPath(id, form), body, leaving)
export const sendAnswers = (id: string, form: string, body: AnswersBody) => post<SavedAnswers>(formPath(id, form), body)

/** The bytes of an attached file, from the address the server gave. */
export async function readClientFile(url: string, signal?: AbortSignal): Promise<ArrayBuffer | number> {
  try {
    const response = await fetch(url, { signal, cache: "no-store", credentials: "same-origin", redirect: "error", referrerPolicy: "no-referrer" })
    return response.ok ? await response.arrayBuffer() : response.status
  } catch (error) {
    if (signal?.aborted) throw error
    return 0
  }
}

export interface ClientMessage { id: string; author_kind: "client" | "member"; author_name: string; body: string; created_at: string }
export const readMessages = (id: string) => ask<{ messages: ClientMessage[] }>(`${id}/messages`)
export const sendMessage = (id: string, key: string, body: string) => post<{ sent: boolean }>(`${id}/messages`, { key, body })
