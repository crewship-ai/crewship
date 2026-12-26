import { apiFetch } from "@/lib/api-fetch"

import { fileRequestError, FileRequestError, networkFileError } from "./errors"
import { crewContentPath, crewListSubdir } from "./paths"

/**
 * The crew file API the explorer speaks (docs/specs/crew-files.md). Every
 * item the server lists carries the actions it allows the caller; the client
 * offers exactly those and the server decides again on every request.
 */

/** What the server allows on one item (internal/files/authz). */
export type FileAction = "read" | "write" | "organize" | "restore" | "share" | "purge"

/** The kind of place an item is in, as the server classifies it. */
export type ServerPlace = "agent_home" | "chat" | "runs" | "crew_shared" | "crew_root" | "trash" | "protected" | "outside"

export interface CrewFileItem {
  /** Stable while the item stays at its path. */
  id: string
  /** Storage key: `<crewId>/<slug>/…` or `crews/<crewId>/shared/…`. */
  path: string
  name: string
  size: number
  is_dir: boolean
  mod_time?: string
  etag?: string
  pending?: boolean
  place: ServerPlace
  actions: FileAction[]
}

export interface FolderListing {
  items: CrewFileItem[]
  /** The listed folder's own actions (X-Crewship-Folder-Actions), when the server sent them. */
  folderActions: FileAction[] | null
}

const q = (workspaceId: string) => `workspace_id=${encodeURIComponent(workspaceId)}`

async function send(url: string, init?: RequestInit, kind?: "read"): Promise<Response> {
  let response: Response
  try {
    response = await apiFetch(url, init)
  } catch (error) {
    if (init?.signal?.aborted) throw error
    throw networkFileError(error)
  }
  if (!response.ok) throw await fileRequestError(response, kind)
  return response
}

function actionsOf(raw: unknown): FileAction[] {
  return Array.isArray(raw) ? raw.filter((a): a is FileAction => typeof a === "string") : []
}

/** One item as the file routes list it. */
export function toCrewFileItem(row: Record<string, unknown>): CrewFileItem {
  return {
    id: String(row.id ?? row.path ?? ""),
    path: String(row.path ?? ""),
    name: String(row.name ?? ""),
    size: typeof row.size === "number" ? row.size : 0,
    is_dir: row.is_dir === true,
    mod_time: typeof row.mod_time === "string" ? row.mod_time : undefined,
    etag: typeof row.etag === "string" && row.etag ? row.etag : undefined,
    pending: row.pending === true,
    place: (typeof row.place === "string" ? row.place : "outside") as ServerPlace,
    actions: actionsOf(row.actions),
  }
}

/** Lists one folder of the crew (storage key; "" is the crew root). */
export async function listFolder(args: { workspaceId: string; crewId: string; folderKey: string; recursive?: boolean; signal?: AbortSignal }): Promise<FolderListing> {
  const subdir = args.folderKey ? crewListSubdir(args.crewId, args.folderKey) : ""
  if (subdir === null) throw new FileRequestError(400, "This folder is not part of the crew.", null)
  const params = [q(args.workspaceId), subdir ? `subdir=${encodeURIComponent(subdir)}` : "", args.recursive ? "recursive=true" : ""].filter(Boolean).join("&")
  const response = await send(`/api/v1/crews/${encodeURIComponent(args.crewId)}/files?${params}`, { signal: args.signal }, "read")
  const header = response.headers.get("X-Crewship-Folder-Actions")
  const rows = ((await response.json()) as Record<string, unknown>[] | null) ?? []
  const items = rows.map(toCrewFileItem).filter(item => item.path && item.name)
  return { items, folderActions: header === null ? null : actionsOf(header.split(",").filter(Boolean)) }
}

function contentPath(crewId: string, key: string): string {
  const path = crewContentPath(crewId, key)
  if (path === null) throw new FileRequestError(400, "This path is not part of the crew.", null)
  return path
}

function jsonInit(body: unknown, extra?: Record<string, string>): RequestInit {
  return { method: "POST", headers: { "Content-Type": "application/json", ...extra }, body: JSON.stringify(body) }
}

/** A fresh key per user action: a retry after a lost answer reuses it. */
export function idempotencyKey(): string {
  return typeof crypto !== "undefined" && "randomUUID" in crypto ? crypto.randomUUID() : `${Date.now()}-${Math.random().toString(36).slice(2)}`
}

const base = (crewId: string) => `/api/v1/crews/${encodeURIComponent(crewId)}/files`

export async function makeFolder(args: { workspaceId: string; crewId: string; folderKey: string; key?: string }): Promise<void> {
  await send(`${base(args.crewId)}/mkdir?${q(args.workspaceId)}`, jsonInit({ path: contentPath(args.crewId, args.folderKey) }, { "Idempotency-Key": args.key ?? idempotencyKey() }))
}

/** Moves (renames) or copies one item. `etag` binds a move to the version seen. */
export async function moveItem(args: { workspaceId: string; crewId: string; from: string; to: string; copy?: boolean; etag?: string; key?: string }): Promise<{ pending?: boolean }> {
  const headers: Record<string, string> = { "Idempotency-Key": args.key ?? idempotencyKey() }
  if (args.etag) headers["If-Match"] = args.etag
  const response = await send(`${base(args.crewId)}/move?${q(args.workspaceId)}`, jsonInit({ from: contentPath(args.crewId, args.from), to: contentPath(args.crewId, args.to), copy: !!args.copy }, headers))
  return (await response.json().catch(() => ({}))) as { pending?: boolean }
}

export async function trashItem(args: { workspaceId: string; crewId: string; key: string; idem?: string }): Promise<{ id: string }> {
  const response = await send(`${base(args.crewId)}/trash?${q(args.workspaceId)}`, jsonInit({ path: contentPath(args.crewId, args.key) }, { "Idempotency-Key": args.idem ?? idempotencyKey() }))
  return (await response.json()) as { id: string }
}

export interface TrashEntry {
  id: string
  name: string
  original_path: string
  is_dir: boolean
  size: number
  deleted_by?: string
  deleted_at: string
  actions: FileAction[]
}

export async function listTrash(args: { workspaceId: string; crewId: string; signal?: AbortSignal }): Promise<TrashEntry[]> {
  const response = await send(`${base(args.crewId)}/trash?${q(args.workspaceId)}`, { signal: args.signal }, "read")
  return ((await response.json()) as TrashEntry[] | null) ?? []
}

export async function restoreItem(args: { workspaceId: string; crewId: string; id: string; to?: string }): Promise<{ path: string }> {
  const body = args.to ? { to: contentPath(args.crewId, args.to) } : {}
  const response = await send(`${base(args.crewId)}/trash/${encodeURIComponent(args.id)}/restore?${q(args.workspaceId)}`, jsonInit(body, { "Idempotency-Key": idempotencyKey() }))
  return (await response.json()) as { path: string }
}

export async function purgeItem(args: { workspaceId: string; crewId: string; id: string }): Promise<void> {
  await send(`${base(args.crewId)}/trash/${encodeURIComponent(args.id)}?${q(args.workspaceId)}`, { method: "DELETE" })
}

export interface FileEvent {
  id: string
  action: string
  path: string
  to?: string
  actor_kind: "person" | "agent"
  actor?: string
  actor_name?: string
  source: string
  run_id?: string
  at: string
}

export async function fileActivity(args: { workspaceId: string; crewId: string; key?: string; signal?: AbortSignal }): Promise<FileEvent[]> {
  const path = args.key ? `&path=${encodeURIComponent(contentPath(args.crewId, args.key))}` : ""
  const response = await send(`${base(args.crewId)}/activity?${q(args.workspaceId)}${path}`, { signal: args.signal }, "read")
  return ((await response.json()) as FileEvent[] | null) ?? []
}

export interface FileGrant {
  id: string
  path: string
  user_id: string
  email?: string
  name?: string
  level: "viewer" | "editor" | "manager"
  expires_at?: string
}

export async function listGrants(args: { workspaceId: string; crewId: string; key: string; signal?: AbortSignal }): Promise<FileGrant[]> {
  const response = await send(`${base(args.crewId)}/grants?${q(args.workspaceId)}&path=${encodeURIComponent(contentPath(args.crewId, args.key))}`, { signal: args.signal }, "read")
  return ((await response.json()) as FileGrant[] | null) ?? []
}

export async function createGrant(args: { workspaceId: string; crewId: string; key: string; userId: string; level: FileGrant["level"] }): Promise<{ effective_level: string }> {
  const response = await send(`${base(args.crewId)}/grants?${q(args.workspaceId)}`, jsonInit({ path: contentPath(args.crewId, args.key), user_id: args.userId, level: args.level }))
  return (await response.json()) as { effective_level: string }
}

export async function revokeGrant(args: { workspaceId: string; crewId: string; id: string }): Promise<void> {
  await send(`${base(args.crewId)}/grants/${encodeURIComponent(args.id)}?${q(args.workspaceId)}`, { method: "DELETE" })
}

/** A free name in the same folder for "Keep both": `report (2).md`. */
export function keepBothName(name: string, taken: ReadonlySet<string>): string {
  const dot = name.lastIndexOf(".")
  const stem = dot > 0 ? name.slice(0, dot) : name
  const ext = dot > 0 ? name.slice(dot) : ""
  for (let n = 2; n < 1000; n++) {
    const candidate = `${stem} (${n})${ext}`
    if (!taken.has(candidate)) return candidate
  }
  return `${stem} (${Date.now()})${ext}`
}

/** The parent folder of a storage key. */
export function parentKey(key: string): string {
  const i = key.lastIndexOf("/")
  return i > 0 ? key.slice(0, i) : ""
}

/** The CLI command that does the same, shown in the detail pane. */
export function cliAddress(crewId: string, key: string, crewSlug?: string | null): string {
  const shared = `crews/${crewId}/shared`
  if (key === shared || key.startsWith(`${shared}/`)) return `crew:${crewSlug || crewId}/shared${key.slice(shared.length)}`
  const rest = key.startsWith(`${crewId}/`) ? key.slice(crewId.length + 1) : key
  const [slug, ...inner] = rest.split("/")
  return `agent:${slug}${inner.length ? `/${inner.join("/")}` : "/"}`
}

// Compare streams without buffering two entire downloads. Chunk boundaries
// need not match, and both streams must reach the listed length.
export async function sameFile(workspaceId: string, crewId: string, source: CrewFileItem, target: CrewFileItem): Promise<boolean> {
  if (target.pending) throw new Error("Cannot compare a pending copy")
  if (source.is_dir || target.is_dir || source.size !== target.size) return false
  const controller = new AbortController()
  const read = async (path: string) => {
    const response = await send(`${base(crewId)}/download?${q(workspaceId)}&path=${encodeURIComponent(contentPath(crewId, path))}`,
      { cache: "no-store", redirect: "error", signal: controller.signal }, "read")
    if (response.status !== 200 || !response.body) throw new Error("Incomplete download")
    return response.body.getReader()
  }
  try {
    const a = await read(target.path)
    const b = await read(source.path)
    let left = await a.read()
    let right = await b.read()
    let length = 0
    while (!left.done && !right.done) {
      const n = Math.min(left.value.length, right.value.length)
      for (let i = 0; i < n; i++) if (left.value[i] !== right.value[i]) return false
      length += n
      left = n === left.value.length ? await a.read() : { done: false, value: left.value.subarray(n) }
      right = n === right.value.length ? await b.read() : { done: false, value: right.value.subarray(n) }
    }
    if (!left.done || !right.done) throw new Error("Incomplete download")
    if (length !== source.size || length !== target.size) throw new Error("File changed during comparison")
    return true
  } finally {
    controller.abort()
  }
}
