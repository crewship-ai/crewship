import { apiFetch } from "@/lib/api-fetch"

/*
 * Short addresses, /artifacts/<name>. The server owns every rule about names
 * (internal/api/pages_artifact_address.go); the shape here only decides whether
 * asking it makes sense. An ID never asks.
 */
const NAME = /^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$/
const LIKE_ID = /^(c[a-z0-9]{20,}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/

export const mayBeAddress = (segment: string) => NAME.test(segment) && !LIKE_ID.test(segment)

/** What an address opens for this person; version 0 tells the owner that nothing is shared yet. */
export interface AddressTarget { pageId: string; workspaceId: string; version: number }
export interface ArtifactAddress { name: string; url: string; earlier: string[] }

export class AddressError extends Error {
  constructor(message: string, readonly status: number, readonly code = "", readonly suggestion = "") { super(message) }
}

const isRecord = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)
const text = (value: unknown) => typeof value === "string" ? value : ""

async function read(path: string, init?: RequestInit): Promise<Record<string, unknown>> {
  const response = await apiFetch(path, { cache: "no-store", ...init })
  const body: unknown = await response.json().catch(() => null)
  if (response.ok && isRecord(body)) return body
  const said = isRecord(body) ? body : {}
  throw new AddressError(text(said.error) || "The server did not answer as expected.", response.ok ? 502 : response.status, text(said.code), text(said.suggestion))
}

/** Null when the address opens nothing for this person, for whatever reason. */
export async function resolveAddress(name: string, signal?: AbortSignal): Promise<AddressTarget | null> {
  try {
    const body = await read(`/api/v1/artifact-addresses/${encodeURIComponent(name)}`, { signal })
    const target = { pageId: text(body.page_id), workspaceId: text(body.workspace_id), version: Number(body.version) }
    if (!target.pageId || !target.workspaceId || !Number.isSafeInteger(target.version)) throw new AddressError("The server did not answer as expected.", 502)
    return target
  } catch (error) {
    if (error instanceof AddressError && error.status === 404) return null
    throw error
  }
}

function addressOf(body: Record<string, unknown>): ArtifactAddress {
  return { name: text(body.name), url: text(body.url), earlier: Array.isArray(body.earlier) ? body.earlier.filter((name): name is string => typeof name === "string") : [] }
}
const path = (workspaceId: string, slug: string) => `/api/v1/pages/${encodeURIComponent(slug)}/artifact/address?${new URLSearchParams({ workspace_id: workspaceId })}`

export const readAddress = async (workspaceId: string, slug: string, signal?: AbortSignal) => addressOf(await read(path(workspaceId, slug), { signal }))
export const saveAddress = async (workspaceId: string, slug: string, name: string, reassign: boolean) =>
  addressOf(await read(path(workspaceId, slug), { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name, reassign }) }))
export const removeAddress = async (workspaceId: string, slug: string) => addressOf(await read(path(workspaceId, slug), { method: "DELETE" }))
