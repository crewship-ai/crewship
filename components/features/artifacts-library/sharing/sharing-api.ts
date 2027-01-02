"use client"

import { bulkReaders } from "./craft-readers"
import { useEffect, useMemo, useRef } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api-fetch"
import { apiErrorMessage } from "@/lib/api-error"
import { artifactsSharingMock } from "@/lib/feature-flags"
import { useSessionSafe } from "@/hooks/use-auth"
import type { LibraryItem } from "../library-items"

/*
 * Sharing for the Artifacts library, by the owner's decision of 28 October:
 * three levels, Read < Comment < Edit, workspace only, no expiry, no guests.
 * Test items are a server flag, archive never deletes, only an archived item
 * can be deleted here, and every bulk change is shown as a dry run before it is
 * applied.
 *
 * The HTTP client speaks the routes #4444 serves, and only those:
 *
 *   GET            /api/v1/pages/{slug}/access        subjects[].sources: every path, with its permissions
 *   GET/PUT/DELETE /api/v1/pages/{slug}/grants        one row per (subject, level); DELETE by query
 *   GET/PUT        /api/v1/page-folders/{slug}/acl    can_write: Read or Edit, no Comment, no default audience
 *   DELETE         /api/v1/page-folders/{slug}/acl/{type}/{id}   the workspace spelled `workspace/workspace`
 *   POST           /api/v1/pages/{slug}/archive|unarchive        dry_run → review_token → confirm
 *   POST           /api/v1/pages/{slug}/archive/delete           dry_run → pages_version, content_state → confirm; archived pages only
 *   POST           /api/v1/page-folders/{slug}/pages             the same review, with before/after access
 *   DELETE         /api/v1/page-folders/{slug}/pages/{page}      to Unfiled; the server does not preview it
 *
 * There is no `/pages/bulk`: a bulk action is that page's own reviewed route,
 * once per item. What the server does not offer (a folder's default audience,
 * Comment on a folder, an atomic folder save, a preview of leaving a folder)
 * is reported through `capabilities`, and the screens say so instead of
 * sending writes the server would refuse or ignore.
 *
 * `artifactsSharingMock()` swaps in an in-memory implementation of the same
 * interface, which still shows the agreed 19:40 extras for the demo.
 */

export const SHARE_LEVELS = ["read", "comment", "write"] as const
export type ShareLevel = (typeof SHARE_LEVELS)[number]
export type ShareSubjectType = "user" | "crew" | "workspace"
/** Only an artifact's owner adds an agent; a folder has no such entry. */
export type AccessSubjectType = ShareSubjectType | "agent"
export type AccessVia = "owner" | "grant" | "folder" | "role" | "crew"

export const SHARE_LEVEL_LABEL: Record<ShareLevel, string> = { read: "Read", comment: "Comment", write: "Edit" }
export const SHARE_LEVEL_MEANING: Record<ShareLevel, string> = {
  read: "Opens the shared version.",
  comment: "Opens the shared version and leaves comments for the agent. Cannot change content, versions or sharing.",
  write: "Opens and edits, publishes versions and restores older ones.",
}
/**
 * Every level the Access list can show. `propose` is an agent's only (R71
 * §0.14/7): it reads and proposes, a person accepts or rejects, and it never
 * edits. People never hold it, and the Share picker offers it for agents only.
 */
export type AccessLevel = ShareLevel | "propose"
export const AGENT_LEVELS = ["read", "propose", "write"] as const
export type AgentLevel = (typeof AGENT_LEVELS)[number]
export const ACCESS_LEVEL_LABEL: Record<AccessLevel, string> = { ...SHARE_LEVEL_LABEL, propose: "Can propose" }
export const ACCESS_LEVEL_MEANING: Record<AccessLevel, string> = {
  ...SHARE_LEVEL_MEANING,
  propose: "An agent that reads and proposes changes; a person accepts or rejects each one. It never edits.",
}
/** What a level means for an agent, which never publishes or shares. */
export const AGENT_LEVEL_MEANING: Record<AgentLevel, string> = {
  read: "The agent finds and reads it in your own chat with it.",
  propose: ACCESS_LEVEL_MEANING.propose,
  write: "The agent finds, reads and changes it in your own chat with it. It never shares it.",
}
const ACCESS_RANK: Record<AccessLevel, number> = { read: 0, comment: 1, propose: 2, write: 3 }
export const levelRank = (level: AccessLevel) => ACCESS_RANK[level]

export interface AccessEntry {
  subjectType: AccessSubjectType
  /** Empty for the workspace. */
  subjectId: string
  label: string
  level: AccessLevel
  via: AccessVia
  folderSlug?: string
  folderName?: string
  /** The crew whose membership opens it (via `crew`). */
  crew?: string
  /** A grant the server keeps but does not honour today, and why. */
  directLevels?: AccessLevel[]
  effective?: ShareLevel
  produce?: boolean
  inactive?: string
}

/**
 * The agent that made the owner's Craft document in a private chat with them.
 * It may change the document in that chat without any share while `editsOn`.
 */
export interface CreatorAgent { agentId: string; chatId: string; editsOn: boolean }

export type DefaultAudience = "private" | "folder"
/** What the agents of a folder's crew may do with its non-private artifacts (#5317 D2): never edit. */
export type FolderAgentLevel = "none" | "read" | "propose"
/** Levels the dialog always offers. `propose` is offered only where the server
 * names the kinds on which it gives a real proposal (`suggestKinds`, #5317 step
 * 5.2: Docs); on every other kind it reads like `read`. */
export const FOLDER_AGENT_LEVELS: readonly FolderAgentLevel[] = ["none", "read"]
export const FOLDER_AGENT_LABEL: Record<FolderAgentLevel, string> = { none: "No access", read: "Viewer", propose: "Can suggest" }
type RecipientLevels = Record<string, ShareLevel[]>

function recipientLevels(body: unknown): RecipientLevels {
  if (!isRecord(body) || !isRecord(body.recipient_levels)) return {}
  return Object.fromEntries(Object.entries(body.recipient_levels).map(([id, levels]) =>
    [id, SHARE_LEVELS.filter(level => Array.isArray(levels) && levels.includes(level))]))
}

export interface FolderSettings {
  conditionalVersion?: number
  recipientLevels?: RecipientLevels
  slug: string
  /** Null where the server has no default audience for new artifacts. */
  defaultAudience: DefaultAudience | null
  /** Who the folder itself shares with. */
  entries: AccessEntry[]
  /** The crew's agents row, with the version it was read at; absent where it would not take effect. */
  agents?: { level: FolderAgentLevel; aclVersion: number; suggestKinds?: readonly string[] } | null
}

export type BulkAction = "archive" | "unarchive" | "move" | "share" | "delete"
/** What a confirmation needs from its preview; opaque to the screens. */
export interface BulkReview { grant?: { subject: string; level: ShareLevel; expected: AccessLevel[] }; token?: string; pagesVersion?: number; aclVersion?: number; from?: string; pageId?: string; contentState?: string }
export interface BulkRequest {
  action: BulkAction
  items: LibraryItem[]
  /** Move target; null is Unfiled. */
  folder?: { slug: string; name: string } | null
  subjectType?: ShareSubjectType
  subjectId?: string
  subjectLabel?: string
  level?: ShareLevel
  dryRun: boolean
  /** The preview rows being confirmed; an item without one is not applied. */
  reviewed?: BulkItemResult[]
}
export interface BulkItemResult {
  slug: string
  ok: boolean
  reason?: string
  unconfirmed?: boolean
  gains: AccessEntry[]
  loses: AccessEntry[]
  /** What the preview could not show, said plainly. */
  note?: string
  review?: BulkReview
}
export interface BulkResult { dryRun: boolean; items: BulkItemResult[] }

export interface ShareInput { expectedLevels?: AccessLevel[]; subjectType: ShareSubjectType | "agent"; subjectId: string; label: string; level: AccessLevel }

/** Archive and test state the list needs before the page fields arrive. */
export interface LibraryState { archived: ReadonlySet<string>; test: ReadonlySet<string>; deleted?: ReadonlySet<string>; moved?: ReadonlyMap<string, { slug: string; name: string } | null> }

/** What this implementation can do; the screens hide the rest. */
export interface SharingCapabilities {
  folderDefaultAudience: boolean
  /** The levels a folder entry can carry. */
  folderLevels: readonly ShareLevel[]
  /** One request for the whole folder; otherwise a failure can leave part saved. */
  atomicFolderSave: boolean
}

export interface SharingApi {
  mock: boolean
  capabilities: SharingCapabilities
  access(item: LibraryItem, signal?: AbortSignal): Promise<AccessEntry[]>
  accessDetails?(item: LibraryItem, signal?: AbortSignal): Promise<{ entries: AccessEntry[]; recipients: RecipientLevels }>
  share(item: LibraryItem, input: ShareInput): Promise<void>
  /** Answers which agent made the document, when the server says so: its own edits outlast its share. */
  revoke(item: LibraryItem, subjectType: AccessSubjectType, subjectId: string): Promise<CreatorAgent | null>
  /** Turns off "Allow agent edits" of the document in the chat whose agent made it. */
  stopCreatorEdits(item: LibraryItem, chatId: string): Promise<void>
  folderSettings(slug: string, signal?: AbortSignal): Promise<FolderSettings>
  saveFolderSettings(slug: string, settings: Pick<FolderSettings, "defaultAudience" | "entries">, original?: AccessEntry[], confirmed?: (entries: AccessEntry[]) => void): Promise<void>
  /** Compare-and-set against the version the settings were read at (a stale one is refused); returns the new acl_version. */
  saveFolderAgents(slug: string, level: FolderAgentLevel, aclVersion: number): Promise<number>
  bulk(request: BulkRequest): Promise<BulkResult>
  libraryState(items: LibraryItem[]): LibraryState
}

export const BULK_LIMIT = 200
export const entryKey = (entry: Pick<AccessEntry, "subjectType" | "subjectId">) => `${entry.subjectType}:${entry.subjectId}`
const EVERYONE = "Everyone in this workspace"
const WITHHELD = "A crew you cannot see"

// ── HTTP, as #4444 serves it ───────────────────────────────────────────────

/** A failure with its status, so a 403 is told apart from a fault. `fromServer`: the text is the server's own, not ours. */
export class SharingError extends Error {
  constructor(message: string, readonly status: number, readonly fromServer = false) { super(message) }
}

export const uncertainWrite = (error: unknown) => !(error instanceof SharingError) || error.status >= 500 || error.status === 408

export class FolderReopenRequired extends SharingError {
  constructor(prefix = "") { super(prefix + "The change is unconfirmed. Reopen folder settings to check access before saving again.", 503) }
}

/**
 * What the Share dialog says about a failure. The server's own text is written
 * for logs and the CLI ("page "x" not found") and never shown here; its status
 * decides the sentence. Our own sentences pass through.
 */
export function sharingMessage(error: Error): string {
  if (!(error instanceof SharingError)) return "The server could not be reached. Check the connection and try again."
  if (!error.fromServer) return error.message
  switch (error.status) {
    case 401: return "You are signed out. Sign in and try again."
    case 403: return "You can't change who opens this artifact. Ask its owner."
    case 404: return "This artifact isn't available to you for sharing. Ask its owner."
    case 409: return "This can't be shared as it is now. Close this dialog, check the artifact and try again."
    case 429: return "Too many changes at once. Wait a moment and try again."
  }
  return error.status >= 500 ? "The server did not confirm this. Open it again to see who has access." : "The server did not accept this. Nothing was changed."
}

async function send(path: string, init?: RequestInit): Promise<unknown> {
  const res = await apiFetch(path, init)
  const text = await res.text()
  let body: unknown = null
  try { body = text ? JSON.parse(text) : null } catch { body = { detail: text } }
  if (!res.ok) throw new SharingError(apiErrorMessage(body, `Request failed (${res.status})`), res.status, true)
  return body
}
const JSON_INIT = (method: string, body: unknown): RequestInit => ({ method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) })
const unreadable = (what: string) => new SharingError(`The server's ${what} could not be read; nothing is shown rather than a guess.`, 502)
const isRecord = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)
const str = (value: unknown) => typeof value === "string" ? value : ""

interface WirePermissions { read?: boolean; comment?: boolean; edit?: boolean }
/** Edit, Comment and Read are the human ladder; produce is not on it. */
function permissionLevel(p: unknown): ShareLevel | null {
  if (!isRecord(p)) return null
  const perms = p as WirePermissions
  return perms.edit ? "write" : perms.comment ? "comment" : perms.read ? "read" : null
}
const HUMAN_LEVEL = (level: string): level is ShareLevel => (SHARE_LEVELS as readonly string[]).includes(level)
/** A level this list shows for the subject: people climb the human ladder, agents read, propose or edit. */
const LISTED_LEVEL = (type: AccessSubjectType, level: string): level is AccessLevel =>
  type === "agent" ? (AGENT_LEVELS as readonly string[]).includes(level) : HUMAN_LEVEL(level)
const SUBJECT_TYPES = ["user", "crew", "workspace", "agent"] as const
const subjectType = (value: unknown): AccessSubjectType | null => (SUBJECT_TYPES as readonly unknown[]).includes(value) ? value as AccessSubjectType : null

interface WireGrant { subject_type: AccessSubjectType; subject: string; subject_id: string; level: AccessLevel; live: boolean; inert_reason?: string }

/** The direct grants: the only rows Remove and a level change act on (Codex 1, 20:16). */
function grantRows(body: unknown): WireGrant[] {
  if (!isRecord(body) || !Array.isArray(body.grants)) throw unreadable("grant list")
  return body.grants.flatMap(raw => {
    if (!isRecord(raw)) return []
    const type = subjectType(raw.subject_type)
    const level = str(raw.level)
    if (!type || !LISTED_LEVEL(type, level)) return []
    return [{ subject_type: type, subject: str(raw.subject), subject_id: type === "workspace" ? "" : str(raw.subject_id), level, live: raw.live !== false, ...(str(raw.inert_reason) ? { inert_reason: str(raw.inert_reason) } : {}) }]
  })
}

function creatorAgent(body: unknown): CreatorAgent | null {
  const c = isRecord(body) ? body.creator_agent : null
  return isRecord(c) && str(c.agent_id) && str(c.chat_id) && typeof c.edits_on === "boolean" ? { agentId: str(c.agent_id), chatId: str(c.chat_id), editsOn: c.edits_on } : null
}

/** One row per path that is not a grant: owner, role, owning crew, folder. */
function accessRows(subjects: unknown[], folder: LibraryItem["folder"]) {
  const effective = new Map<string, Pick<AccessEntry, "effective" | "produce">>()
  const rows: AccessEntry[] = []
  const labels = new Map<string, string>()
  for (const raw of subjects) {
    if (!isRecord(raw)) continue
    const type = subjectType(raw.subject_type)
    const id = str(raw.subject_id)
    if (!type || type === "workspace") continue
    const withheld = id === "withheld"
    const label = withheld ? WITHHELD : str(raw.label) || id
    labels.set(`${type}:${id}`, label)
    if (isRecord(raw.effective_permissions)) {
      const level = type === "user" && permissionLevel(raw.effective_permissions)
      effective.set(`${type}:${id}`, { ...(level && { effective: level }), ...(raw.effective_permissions.produce === true && { produce: true }) })
    }
    if (type === "agent" || !Array.isArray(raw.sources)) continue
    for (const source of raw.sources) {
      if (!isRecord(source)) continue
      const path = str(source.path)
      const level = permissionLevel(source.permissions)
      if (!level || path.startsWith("grant:")) continue
      const base = { subjectType: type, subjectId: id, label, level }
      if (path === "owner") rows.push({ ...base, via: "owner" })
      else if (path.startsWith("folder:")) {
        const slug = path.slice("folder:".length)
        rows.push({ ...base, via: "folder", folderSlug: slug, ...(folder?.slug === slug ? { folderName: folder.name } : {}) })
      } else if (path.startsWith("crew:") || path.startsWith("panel_crew:")) rows.push({ ...base, via: "crew", crew: path.slice(path.indexOf(":") + 1) })
      else rows.push({ ...base, via: "role" })
    }
  }
  return { rows, labels, effective }
}

/** One row per subject that holds a grant: its strongest live level, or the inert one and why. */
function directGrants(grants: WireGrant[], labels: Map<string, string>): AccessEntry[] {
  const best = new Map<string, WireGrant>()
  const levels = new Map<string, AccessLevel[]>()
  const better = (a: WireGrant, b: WireGrant) => a.live !== b.live ? a.live : levelRank(a.level) > levelRank(b.level)
  for (const g of grants) {
    const key = `${g.subject_type}:${g.subject_id}`
    levels.set(key, [...(levels.get(key) ?? []), g.level])
    const held = best.get(key)
    if (!held || better(g, held)) best.set(key, g)
  }
  return [...best.entries()].map(([key, g]) => ({
    directLevels: levels.get(key), subjectType: g.subject_type, subjectId: g.subject_id, level: g.level, via: "grant" as const,
    label: g.subject_type === "workspace" ? EVERYONE : labels.get(key) ?? (g.subject || g.subject_id),
    ...(g.live ? {} : { inactive: g.inert_reason || "Not in effect" }),
  }))
}

/** Runs one request per item, a few at a time, in the items' order. */
async function each<T, R>(list: T[], run: (value: T) => Promise<R>, width = 4): Promise<R[]> {
  const out = new Array<R>(list.length)
  let next = 0
  await Promise.all(Array.from({ length: Math.min(width, list.length) }, async () => {
    while (next < list.length) { const i = next++; out[i] = await run(list[i]) }
  }))
  return out
}
const reasonOf = (error: unknown) => error instanceof Error && error.message ? error.message : "Not allowed."
const refuse = (slug: string, reason: string): BulkItemResult => ({ slug, ok: false, reason, gains: [], loses: [] })

export const HTTP_CAPABILITIES: SharingCapabilities = { folderDefaultAudience: false, folderLevels: ["read", "write"], atomicFolderSave: false }

/**
 * Checked before every request of one operation. It throws once the
 * operation is retired (another session, scope or an unmounted caller), so
 * an ACL change started by one person never sends its next request as anyone else.
 */
export type RequestGuard = () => void

export function httpSharingApi(workspaceId: string, guard?: RequestGuard, operation?: AbortSignal): SharingApi {
  // The operation's signal rides every request, so apiFetch's own retry after
  // a token refresh is cancelled too once the operation is retired.
  const call = (path: string, init?: RequestInit) => { guard?.(); return send(path, { ...init, signal: init?.signal ?? operation }) }
  const ws = `workspace_id=${encodeURIComponent(workspaceId)}`
  const page = (slug: string) => `/api/v1/pages/${encodeURIComponent(slug)}`
  const folder = (slug: string) => `/api/v1/page-folders/${encodeURIComponent(slug)}`
  const grantQuery = (type: AccessSubjectType, id: string, level?: AccessLevel) =>
    `${ws}&subject_type=${type}${type === "workspace" ? "" : `&subject=${encodeURIComponent(id)}`}${level ? `&level=${level}` : ""}`
  const readGrants = async (slug: string, signal?: AbortSignal) => grantRows(await call(`${page(slug)}/grants?${ws}`, { signal }))
  const heldLevels = (grants: WireGrant[], type: AccessSubjectType, id: string) =>
    grants.filter(g => g.subject_type === type && (type === "workspace" || g.subject_id === id)).map(g => g.level)

  async function accessDetails(item: LibraryItem, signal?: AbortSignal) {
    const subjects: unknown[] = []
    const readSubjects = async () => {
      let cursor = ""
      for (let pages = 0; pages < 20; pages++) {
        const body = await call(`${page(item.slug)}/access?${ws}&limit=1000${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`, { signal })
        if (!isRecord(body) || !Array.isArray(body.subjects)) throw unreadable("access list")
        subjects.push(...body.subjects)
        cursor = str(body.next_cursor)
        if (!cursor) return
      }
      throw unreadable("access list (too many pages)")
    }
    const [, grants] = await Promise.all([readSubjects(), call(`${page(item.slug)}/grants?${ws}&recipient_options=1`, { signal })])
    const { rows, labels, effective } = accessRows(subjects, item.folder)
    return { conditionalWrites: isRecord(grants) && grants.conditional_writes === true, entries: [...rows, ...directGrants(grantRows(grants), labels).map(entry => ({ ...entry, ...effective.get(entryKey(entry)) }))], recipients: recipientLevels(grants) }
  }

  async function access(item: LibraryItem, signal?: AbortSignal) {
    return (await accessDetails(item, signal)).entries
  }

  async function readFolder(slug: string, signal?: AbortSignal): Promise<FolderSettings> {
    const body = await call(`${folder(slug)}/acl?${ws}&recipient_options=1`, { signal })
    if (!isRecord(body) || !Array.isArray(body.acl)) throw unreadable("folder permissions")
    const entries = body.acl.flatMap((raw): AccessEntry[] => {
      if (!isRecord(raw)) return []
      const type = subjectType(raw.subject_type)
      if (!type || type === "agent") return []
      const id = type === "workspace" ? "" : str(raw.subject_id)
      return [{ subjectType: type, subjectId: id, label: type === "workspace" ? EVERYONE : str(raw.label) || id, level: raw.can_write === true ? "write" : "read", via: "folder" }]
    })
    const level = (["none", "read", "propose"] as const).find(l => l === body.agent_access)
    // agent_propose_kinds: the UI kinds on which `propose` gives a real proposal; absent from a server without one.
    const suggestKinds = Array.isArray(body.agent_propose_kinds) ? body.agent_propose_kinds.filter((k): k is string => typeof k === "string") : []
    const agents = body.agent_access_available === true && level && typeof body.acl_version === "number" ? { level, aclVersion: body.acl_version, suggestKinds } : null
    const conditionalVersion = body.conditional_writes === true && typeof body.acl_version === "number" && Number.isSafeInteger(body.acl_version) && body.acl_version >= 0 ? body.acl_version : undefined
    return { slug, conditionalVersion, defaultAudience: null, entries, agents, recipientLevels: recipientLevels(body) }
  }

  const put = (slug: string, type: AccessSubjectType, id: string, level: AccessLevel, held?: AccessLevel[]) =>
    call(`${page(slug)}/grants?${ws}`, JSON_INIT("PUT", { subject_type: type, ...(type === "workspace" ? {} : { subject: id }), level, ...(held?.length && { replace_levels: held }) }))
  const remove = (slug: string, type: AccessSubjectType, id: string, level: AccessLevel) =>
    call(`${page(slug)}/grants?${grantQuery(type, id, level)}`, { method: "DELETE" })

  return {
    mock: false,
    capabilities: HTTP_CAPABILITIES,
    access, accessDetails,
    async share(item, input) {
      const { subjectType, subjectId, level } = input
      const conflict = () => new SharingError("Access changed while sharing was open. Check the latest levels before trying again.", 409)
      // Check older servers before sending anything. The conditional PUT also
      // fences changes made between this read and the write on newer servers.
      const currentLevels = heldLevels(await readGrants(item.slug), subjectType, subjectId)
      const held = input.expectedLevels ?? currentLevels
      if (held.length !== currentLevels.length || held.some(level => !currentLevels.includes(level))) throw conflict()
      try {
        await put(item.slug, subjectType, subjectId, level, held)
        if (!held.length) return
      } catch (error) {
        if (error instanceof SharingError && error.status === 409 && held.length) throw conflict()
        if (error instanceof SharingError && error.status < 500 && error.status !== 408) throw error
      }
      // A lost response can follow a commit. Older servers may ignore replace_levels.
      const current = await readGrants(item.slug).catch(() => null)
      if (current) {
        const levels = heldLevels(current, subjectType, subjectId)
        const live = heldLevels(current.filter(g => g.live), subjectType, subjectId)
        if (levels.length === 1 && live.includes(level)) return
        const remaining = live.find(other => other !== level)
        if (remaining) throw new SharingError(`${input.label} still has ${ACCESS_LEVEL_LABEL[remaining]}. Check access before trying again.`, 409)
      }
      throw new SharingError("We couldn’t confirm the change. Reopen sharing to check access.", 503)
    },
    async revoke(item, type, id) {
      // Each human level by name: an agent's produce grant on the same subject is not this dialog's.
      let creator: CreatorAgent | null = null
      for (const level of new Set(heldLevels(await readGrants(item.slug), type, id))) creator = creatorAgent(await remove(item.slug, type, id, level))
      return creator
    },
    async stopCreatorEdits(item, chatId) {
      await call(`${page(item.slug)}/craft/agent-access?${ws}`, JSON_INIT("PUT", { chat_id: chatId, allowed: false }))
    },
    folderSettings: readFolder,
    async saveFolderAgents(slug, level, aclVersion) {
      const body = await call(`${folder(slug)}/agent-access?${ws}`, JSON_INIT("PUT", { level, acl_version: aclVersion })) as { acl_version?: unknown } | null
      if (typeof body?.acl_version !== "number") throw unreadable("agent access version")
      return body.acl_version
    },
    async saveFolderSettings(slug, settings, original, confirmed) {
      if (settings.defaultAudience !== null) throw new SharingError("This server has no default audience for new artifacts in a folder.", 400)
      if (settings.entries.some(e => e.level === "comment")) throw new SharingError("A folder shares Read or Edit; Comment is set on each artifact.", 400)
      if (!original) throw new SharingError("Reopen folder settings before saving.", 409)
      const wanted = new Map(settings.entries.map(e => [entryKey(e), e]))
      const was = new Map(original.map(e => [entryKey(e), e]))
      const changed = [...new Set([...was.keys(), ...wanted.keys()])].filter(key => was.get(key)?.level !== wanted.get(key)?.level)
      if (!changed.length) return
      const fresh = await readFolder(slug)
      if (fresh.conditionalVersion === undefined) throw new SharingError("Update the server before editing folder access.", 409)
      const current = new Map(fresh.entries.map(e => [entryKey(e), e]))
      const conflict = () => new SharingError("Folder access changed. Reopen settings and review the current entries.", 409)
      // A retry can see a partially saved form. Only send edits still outstanding.
      const pending = changed.filter(key => current.get(key)?.level !== wanted.get(key)?.level)
      if (pending.some(key => current.get(key)?.level !== was.get(key)?.level)) throw conflict()
      const baseline = new Map(was)
      const remember = (key: string) => {
        const entry = wanted.get(key)
        if (entry) baseline.set(key, entry)
        else baseline.delete(key)
        confirmed?.([...baseline.values()])
      }
      for (const key of changed) if (!pending.includes(key)) remember(key)
      const saved: string[] = []
      try {
        for (const key of pending) {
          const entry = wanted.get(key)
          const query = `${ws}&acl_version=${fresh.conditionalVersion + saved.length}`
          if (entry) {
            await call(`${folder(slug)}/acl?${query}`, JSON_INIT("PUT", { subject_type: entry.subjectType, ...(entry.subjectType === "workspace" ? {} : { subject_id: entry.subjectId }), can_write: entry.level === "write" }))
          } else {
            const removed = was.get(key)!
            await call(`${folder(slug)}/acl/${removed.subjectType}/${removed.subjectType === "workspace" ? "workspace" : encodeURIComponent(removed.subjectId)}?${query}`, { method: "DELETE" })
          }
          saved.push((entry ?? was.get(key)!).label)
          remember(key)
        }
      } catch (cause) {
        const prefix = saved.length ? `Saved changes for ${saved.join(", ")}. ` : ""
        if (uncertainWrite(cause)) {
          const key = pending[saved.length]
          const checked = await readFolder(slug).catch(() => null)
          if (checked?.conditionalVersion === undefined) throw new FolderReopenRequired(prefix)
          const actual = checked.entries.find(e => entryKey(e) === key)?.level
          if (actual === wanted.get(key)?.level) {
            remember(key)
            const label = (wanted.get(key) ?? was.get(key)!).label
            throw new SharingError(prefix + `Confirmed the change for ${label} after checking access. Review the remaining changes before saving.`, 409)
          }
          if (actual !== was.get(key)?.level) throw new FolderReopenRequired(prefix)
        }
        const error = cause instanceof SharingError && cause.status === 409 ? conflict() : cause
        if (!saved.length) throw error
        throw new SharingError(`${prefix}${reasonOf(error).replace(/\.?$/, ".")} Reopen the settings to see what the folder has now.`, error instanceof SharingError ? error.status : 500)
      }
    },
    async bulk(request) {
      if (request.items.length > BULK_LIMIT) throw new SharingError(`At most ${BULK_LIMIT} artifacts at once.`, 400)
      const reviewed = new Map((request.reviewed ?? []).filter(r => r.ok).map(r => [r.slug, r.review ?? {}]))
      const needsPreview = (slug: string) => refuse(slug, "Not previewed; preview again before confirming.")
      const version = (item: LibraryItem) => typeof item.pagesVersion === "number" ? item.pagesVersion : null
      const stale = (slug: string) => refuse(slug, "The list is out of date; refresh it and try again.")

      switch (request.action) {
        case "archive":
        case "unarchive": {
          const archiving = request.action === "archive"
          const items = await each(request.items, async (item): Promise<BulkItemResult> => {
            const path = `${page(item.slug)}/${request.action}?${ws}`
            try {
              if (request.dryRun) {
                const pagesVersion = version(item)
                if (pagesVersion === null) return stale(item.slug)
                const body = await call(path, JSON_INIT("POST", { dry_run: true, pages_version: pagesVersion }))
                if (!isRecord(body) || !isRecord(body.before) || typeof body.before.archived !== "boolean") throw unreadable("archive preview")
                if (body.before.archived === archiving) return refuse(item.slug, archiving ? "Already archived" : "Not archived")
                const links = isRecord(body.impact) && typeof body.impact.client_links === "number" ? body.impact.client_links : 0
                const clients = `${links} client link${links === 1 ? "" : "s"}`
                return { slug: item.slug, ok: true, gains: [], loses: [], review: { token: str(body.review_token), pagesVersion },
                  ...(links > 0 && { note: archiving ? `Clients can't open it while it is archived. ${clients} will stop working until you restore it.` : `Clients can open it again: ${clients}.` }) }
              }
              const review = reviewed.get(item.slug)
              if (!review?.token || review.pagesVersion === undefined) return needsPreview(item.slug)
              await call(path, JSON_INIT("POST", { confirm: true, review_token: review.token, pages_version: review.pagesVersion }))
              return { slug: item.slug, ok: true, gains: [], loses: [] }
            } catch (error) { return refuse(item.slug, reasonOf(error)) }
          })
          return { dryRun: request.dryRun, items }
        }
        case "delete": {
          const items = await each(request.items, async (item): Promise<BulkItemResult> => {
            // The immutable id: a slug could name another page by the time it is confirmed.
            const path = (id: string) => `${page("@" + id)}/archive/delete?${ws}`
            try {
              if (request.dryRun) {
                const pagesVersion = version(item)
                if (pagesVersion === null || !item.pageId) return stale(item.slug)
                const body = await call(path(item.pageId), JSON_INIT("POST", { dry_run: true, pages_version: pagesVersion }))
                if (!isRecord(body) || body.dry_run !== true || body.page_id !== item.pageId || typeof body.client_links !== "number" || !str(body.content_state)) throw unreadable("deletion preview")
                const links = body.client_links
                return { slug: item.slug, ok: true, gains: [], loses: [], review: { pageId: item.pageId, pagesVersion, contentState: str(body.content_state) },
                  ...(links > 0 && { note: `${links} client link${links === 1 ? " ends" : "s end"} for good.` }) }
              }
              const review = reviewed.get(item.slug)
              if (!review?.pageId || !review.contentState || review.pagesVersion === undefined) return needsPreview(item.slug)
              await call(path(review.pageId), JSON_INIT("POST", { confirm: true, pages_version: review.pagesVersion, content_state: review.contentState }))
              return { slug: item.slug, ok: true, gains: [], loses: [] }
            } catch (error) {
              if (!request.dryRun && uncertainWrite(error)) {
                return { ...refuse(item.slug, "Deletion not confirmed. Check Archive."), unconfirmed: true }
              }
              return refuse(item.slug, reasonOf(error))
            }
          })
          return { dryRun: request.dryRun, items }
        }
        case "move": {
          const target = request.folder ?? null
          if (!target) {
            const items = await each(request.items, async (item): Promise<BulkItemResult> => {
              const from = item.folder?.slug
              if (!from) return refuse(item.slug, "Already there")
              if (request.dryRun) {
                const pagesVersion = version(item)
                if (pagesVersion === null) return stale(item.slug)
                return { slug: item.slug, ok: true, gains: [], loses: [], note: `Leaves ${item.folder?.name ?? from}; whoever the folder gave access loses it. The server has not previewed this move.`, review: { pagesVersion, from } }
              }
              const review = reviewed.get(item.slug)
              if (review?.pagesVersion === undefined || !review.from) return needsPreview(item.slug)
              try {
                await call(`${folder(review.from)}/pages/${encodeURIComponent(item.slug)}?${ws}`, JSON_INIT("DELETE", { pages_version: review.pagesVersion }))
                return { slug: item.slug, ok: true, gains: [], loses: [] }
              } catch (error) { return refuse(item.slug, reasonOf(error)) }
            })
            return { dryRun: request.dryRun, items }
          }
          let aclVersion: number | null = null
          if (request.dryRun) {
            const meta = await call(`${folder(target.slug)}?${ws}`)
            if (!isRecord(meta) || typeof meta.acl_version !== "number") throw unreadable("folder")
            aclVersion = meta.acl_version
          }
          const items = await each(request.items, async (item): Promise<BulkItemResult> => {
            if (item.folder?.slug === target.slug) return refuse(item.slug, "Already there")
            const path = `${folder(target.slug)}/pages?${ws}`
            try {
              if (request.dryRun) {
                const pagesVersion = version(item)
                if (pagesVersion === null || aclVersion === null) return stale(item.slug)
                const body = await call(path, JSON_INIT("POST", { page: item.slug, pages_version: pagesVersion, acl_version: aclVersion, dry_run: true }))
                if (!isRecord(body) || !Array.isArray(body.changes)) throw unreadable("move preview")
                const withheld = (isRecord(body.before) && body.before.withheld === true) || (isRecord(body.after) && body.after.withheld === true)
                const { gains, loses } = impact(body.changes)
                return {
                  slug: item.slug, ok: true, gains, loses,
                  ...(withheld ? { note: "You cannot see who this folder shares with, so the change in access is not shown." } : {}),
                  review: { token: str(body.review_token), pagesVersion, aclVersion },
                }
              }
              const review = reviewed.get(item.slug)
              if (!review?.token || review.pagesVersion === undefined || review.aclVersion === undefined) return needsPreview(item.slug)
              await call(path, JSON_INIT("POST", { page: item.slug, pages_version: review.pagesVersion, acl_version: review.aclVersion, confirm: true, review_token: review.token }))
              return { slug: item.slug, ok: true, gains: [], loses: [] }
            } catch (error) { return refuse(item.slug, reasonOf(error)) }
          })
          return { dryRun: request.dryRun, items }
        }
        case "share": {
          const type = request.subjectType ?? "workspace"
          const id = type === "workspace" ? "" : request.subjectId ?? ""
          const level = request.level ?? "read"
          const entry: AccessEntry = { subjectType: type, subjectId: id, label: request.subjectLabel ?? (type === "workspace" ? EVERYONE : id), level, via: "grant" }
          const items = await each(request.items, async (item): Promise<BulkItemResult> => {
            const { refusal, note } = bulkReaders(item, level)
            if (refusal) return refuse(item.slug, refusal)
            try {
              if (request.dryRun) {
                // The real access list is the dry run: a 403 is "you cannot share it", a stronger path is "already has it".
                const snapshot = await accessDetails(item)
                const held = snapshot.entries.filter(e => entryKey(e) === entryKey(entry))
                if (held.some(e => !e.inactive && levelRank(e.effective ?? e.level) >= levelRank(level))) return refuse(item.slug, "Already has this access")
                if (!snapshot.conditionalWrites) return refuse(item.slug, "Update the server before sharing in bulk.")
                const expected = held.find(e => e.via === "grant")?.directLevels ?? []
                const review = { grant: { subject: entryKey(entry), level, expected } }
                return { slug: item.slug, ok: true, gains: [entry], loses: [], review, ...(note ? { note } : {}) }
              }
              const grant = reviewed.get(item.slug)?.grant
              if (!grant || grant.subject !== entryKey(entry) || grant.level !== level) return needsPreview(item.slug)
              const verified = (rows: WireGrant[]) => rows.some(row => row.live && row.subject_type === type && row.subject_id === id && row.level === level)
              let confirmed = false
              try {
                const response = await call(`${page(item.slug)}/grants?${ws}`, JSON_INIT("PUT", { subject_type: type, ...(type === "workspace" ? {} : { subject: id }), level, expected_levels: grant.expected }))
                confirmed = verified(grantRows(response))
              } catch (error) {
                if (error instanceof SharingError && error.status < 500 && error.status !== 408) throw error
              }
              if (!confirmed) {
                const rows = await readGrants(item.slug).catch(() => null)
                if (!rows || !verified(rows)) return refuse(item.slug, "Unconfirmed. Check access before trying again.")
              }
              return { slug: item.slug, ok: true, gains: [entry], loses: [] }
            } catch (error) { return refuse(item.slug, error instanceof SharingError && error.status === 409 ? "Access changed. Preview this item again." : reasonOf(error)) }
          })
          return { dryRun: request.dryRun, items }
        }
      }
    },
    libraryState(items) {
      // The server's own flags (`archived`, `created_by_test`), carried on each item; never the name.
      return { archived: new Set(items.filter(i => i.archived).map(i => i.slug)), test: new Set(items.filter(i => i.test).map(i => i.slug)) }
    },
  }
}

/** A reviewed move's `changes[]` as what each subject gains or loses on the human ladder. */
function impact(changes: unknown[]): { gains: AccessEntry[]; loses: AccessEntry[] } {
  const gains: AccessEntry[] = []
  const loses: AccessEntry[] = []
  for (const raw of changes) {
    if (!isRecord(raw)) continue
    const type = subjectType(raw.subject_type)
    if (!type) continue
    const id = str(raw.subject_id)
    const label = id === "withheld" ? WITHHELD : type === "workspace" ? EVERYONE : str(raw.label) || id
    const before = permissionLevel(raw.before)
    const after = permissionLevel(raw.after)
    const rank = (level: ShareLevel | null) => level ? levelRank(level) : -1
    const base = { subjectType: type, subjectId: id, label, via: "folder" as const }
    if (rank(after) > rank(before)) gains.push({ ...base, level: after! })
    else if (rank(after) < rank(before)) loses.push({ ...base, level: before! })
  }
  return { gains, loses }
}

// ── The mock: same interface, held in this browser ─────────────────────────

/** What QA and CLI probes would mark with `origin: "test"`; the mock stands in for that flag. */
const TEST_NAME = /\b(?:test|tests|e2e|qa|probe|smoke|fixture|playwright)\b/i

interface MockStore {
  grants: Record<string, AccessEntry[]>
  folders: Record<string, { defaultAudience: DefaultAudience | null; entries: AccessEntry[]; agents?: FolderAgentLevel; version?: number }>
  archived: string[]
  deleted: string[]
  moved: Record<string, { slug: string; name: string } | null>
}

const stores = new Map<string, MockStore>()
const storageKey = (workspaceId: string) => `artifacts-sharing-mock:${workspaceId}`

function storeFor(workspaceId: string): MockStore {
  let store = stores.get(workspaceId)
  if (store) return store
  store = { grants: {}, folders: {}, archived: [], deleted: [], moved: {} }
  try {
    const saved = window.localStorage.getItem(storageKey(workspaceId))
    if (saved) store = { ...store, ...JSON.parse(saved) as Partial<MockStore> }
  } catch { /* private window or blocked storage: start empty */ }
  stores.set(workspaceId, store)
  return store
}
function persist(workspaceId: string, store: MockStore) {
  // Forgotten meanwhile: a late answer must not come back into a new store.
  if (stores.get(workspaceId) !== store) return
  try { window.localStorage.setItem(storageKey(workspaceId), JSON.stringify(store)) } catch { /* see storeFor */ }
}

/** Test seam: forget every mock workspace. */
export function resetSharingMock() { stores.clear() }

const pause = () => new Promise(resolve => setTimeout(resolve, 120))

export function mockSharingApi(workspaceId: string): SharingApi {
  // Held from the start, so a call that ends after a reset still belongs to the old store.
  const held = storeFor(workspaceId)
  const store = () => held
  const folderOf = (item: LibraryItem) => item.slug in store().moved ? store().moved[item.slug] : item.folder ? { slug: item.folder.slug, name: item.folder.name } : null
  const folderEntries = (target: { slug: string; name: string } | null): AccessEntry[] =>
    target ? (store().folders[target.slug]?.entries ?? []).map(e => ({ ...e, via: "folder" as const, folderSlug: target.slug, folderName: target.name })) : []
  const seeded = (item: LibraryItem): AccessEntry[] => {
    const grants = store().grants
    if (!grants[item.slug]) grants[item.slug] = item.private ? [] : [{ subjectType: "workspace", subjectId: "", label: EVERYONE, level: "read", via: "grant" }]
    return grants[item.slug]
  }
  /** Every path to the item, a direct grant beside a folder's: the Access list says each one. */
  const paths = (item: LibraryItem, target = folderOf(item)): AccessEntry[] => [
    { subjectType: "user", subjectId: "owner", label: item.ownerLabel && item.ownerLabel !== "You" ? item.ownerLabel : "You", level: "write", via: "owner" },
    ...seeded(item), ...folderEntries(target),
  ]
  /** The strongest level per subject, which is what a move gains or loses. */
  const effective = (item: LibraryItem, target = folderOf(item)): AccessEntry[] => {
    const best = new Map<string, AccessEntry>()
    for (const entry of paths(item, target)) {
      const held = best.get(entryKey(entry))
      if (!held || levelRank(entry.level) > levelRank(held.level)) best.set(entryKey(entry), entry)
    }
    return [...best.values()]
  }
  const diff = (before: AccessEntry[], after: AccessEntry[]) => {
    const was = new Map(before.map(e => [entryKey(e), e]))
    const now = new Map(after.map(e => [entryKey(e), e]))
    return {
      gains: after.filter(e => !was.has(entryKey(e)) || levelRank(e.level) > levelRank(was.get(entryKey(e))!.level)),
      loses: before.filter(e => !now.has(entryKey(e)) || levelRank(e.level) > levelRank(now.get(entryKey(e))!.level)),
    }
  }
  return {
    mock: true,
    capabilities: { folderDefaultAudience: true, folderLevels: SHARE_LEVELS, atomicFolderSave: true },
    async access(item) { await pause(); return paths(item) },
    async share(item, input) {
      await pause()
      const list = seeded(item).filter(e => entryKey(e) !== entryKey(input))
      store().grants[item.slug] = [...list, { ...input, subjectId: input.subjectType === "workspace" ? "" : input.subjectId, via: "grant" }]
      persist(workspaceId, held)
    },
    async revoke(item, subjectType, subjectId) {
      await pause()
      store().grants[item.slug] = seeded(item).filter(e => entryKey(e) !== entryKey({ subjectType, subjectId }))
      persist(workspaceId, held)
      return null
    },
    async stopCreatorEdits() { await pause() },
    async folderSettings(slug) {
      await pause()
      const saved = store().folders[slug]
      return { slug, defaultAudience: saved?.defaultAudience ?? "folder", entries: saved?.entries ?? [], agents: { level: saved?.agents ?? "none", aclVersion: saved?.version ?? 0, suggestKinds: ["docs"] } }
    },
    async saveFolderAgents(slug, level, aclVersion) {
      await pause()
      const saved = store().folders[slug] ?? { defaultAudience: "folder", entries: [] }
      if ((saved.version ?? 0) !== aclVersion) throw new SharingError("The folder changed since it was read; reopen its settings.", 409)
      store().folders[slug] = { ...saved, agents: level, version: aclVersion + 1 }
      persist(workspaceId, held)
      return aclVersion + 1
    },
    async saveFolderSettings(slug, settings) {
      await pause()
      const was = store().folders[slug]
      store().folders[slug] = { ...was, defaultAudience: settings.defaultAudience, entries: settings.entries.map(e => ({ ...e, via: "folder" })), version: (was?.version ?? 0) + 1 }
      persist(workspaceId, held)
    },
    async bulk(request) {
      await pause()
      if (request.items.length > BULK_LIMIT) throw new Error(`At most ${BULK_LIMIT} artifacts at once.`)
      const archived = new Set(store().archived)
      const items: BulkItemResult[] = request.items.map(item => {
        const refuse = (reason: string): BulkItemResult => ({ slug: item.slug, ok: false, reason, gains: [], loses: [] })
        const owned = item.ownerLabel === "You"
        switch (request.action) {
          case "archive":
            if (archived.has(item.slug)) return refuse("Already archived")
            if (!owned) return refuse("Only its owner can archive it")
            return { slug: item.slug, ok: true, gains: [], loses: [] }
          case "unarchive":
            return archived.has(item.slug) ? { slug: item.slug, ok: true, gains: [], loses: [] } : refuse("Not archived")
          case "delete":
            if (!archived.has(item.slug) && !item.archived) return refuse("Not archived")
            if (!owned) return refuse("Only its owner can delete it")
            return { slug: item.slug, ok: true, gains: [], loses: [] }
          case "move": {
            const target = request.folder ?? null
            if ((folderOf(item)?.slug ?? null) === (target?.slug ?? null)) return refuse("Already there")
            return { slug: item.slug, ok: true, ...diff(effective(item), effective(item, target)) }
          }
          case "share": {
            if (!owned) return refuse("Only its owner can share it")
            const entry: AccessEntry = { subjectType: request.subjectType ?? "workspace", subjectId: request.subjectId ?? "", label: request.subjectLabel ?? EVERYONE, level: request.level ?? "read", via: "grant" }
            const { refusal, note } = bulkReaders(item, request.level ?? "read")
            if (refusal) return refuse(refusal)
            const before = effective(item)
            const held = before.find(e => entryKey(e) === entryKey(entry))
            if (held && levelRank(held.level) >= levelRank(entry.level)) return refuse("Already has this access")
            return { slug: item.slug, ok: true, gains: [entry], loses: [], ...(note ? { note } : {}) }
          }
        }
      })
      if (!request.dryRun) {
        for (const result of items) {
          if (!result.ok) continue
          const item = request.items.find(i => i.slug === result.slug)!
          if (request.action === "archive") archived.add(item.slug)
          if (request.action === "unarchive") archived.delete(item.slug)
          if (request.action === "delete") { archived.delete(item.slug); store().deleted = [...store().deleted, item.slug] }
          if (request.action === "move") store().moved[item.slug] = request.folder ?? null
          if (request.action === "share") {
            const entry = result.gains[0]
            store().grants[item.slug] = [...seeded(item).filter(e => entryKey(e) !== entryKey(entry)), entry]
          }
        }
        store().archived = [...archived]
        persist(workspaceId, held)
      }
      return { dryRun: request.dryRun, items }
    },
    libraryState(items) {
      return {
        archived: new Set([...store().archived, ...items.filter(item => item.archived).map(item => item.slug)]),
        // The server's flag first; the name stands in for it only in the demo.
        test: new Set(items.filter(item => item.test || TEST_NAME.test(item.name)).map(item => item.slug)),
        deleted: new Set(store().deleted),
        moved: new Map(Object.entries(store().moved)),
      }
    },
  }
}

/** Where a mock move put an item, so the list shows the folder it now sits in. */
export function mockFolderOverride(workspaceId: string, slug: string): { slug: string; name: string } | null | undefined {
  const moved = storeFor(workspaceId).moved
  return slug in moved ? moved[slug] : undefined
}

// ── Hooks ──────────────────────────────────────────────────────────────────

/*
 * Sharing state is private, so every read, displayed result and completion
 * is bound to the signed-in human as well as the workspace and item: a new
 * session or scope gets its own cache entry at once (the old one is never
 * shown), a superseded read is aborted, and a write that finishes after the
 * human changed reports that instead of acting on the new session's screen.
 */

export const sharingKeys = {
  all: (workspaceId: string) => ["artifact-sharing", workspaceId] as const,
  access: (workspaceId: string, slug: string, humanId = "") => ["artifact-sharing", workspaceId, "access", slug, humanId] as const,
  folder: (workspaceId: string, slug: string, humanId = "") => ["artifact-sharing", workspaceId, "folder", slug, humanId] as const,
  state: (workspaceId: string) => ["artifact-sharing", workspaceId, "state"] as const,
}

/** The signed-in human, and a ref that always holds the current one. */
export function useSharingHuman(): { humanId: string | null; current: { readonly current: string | null }; generation: { readonly current: number } } {
  const session = useSessionSafe()
  const humanId = session.status === "authenticated" ? session.data?.user.id ?? null : null
  const current = useRef(humanId)
  current.current = humanId
  // Bumped in render on every change of human, so A → B → A is a new generation too.
  const generation = useRef({ humanId, value: 0 })
  if (generation.current.humanId !== humanId) generation.current = { humanId, value: generation.current.value + 1 }
  return { humanId, current, generation: { get current() { return generation.current.value } } }
}

/** The API for one operation: its requests stop at the first one the guard refuses. */
export function guardedSharingApi(workspaceId: string, guard: RequestGuard, operation?: AbortSignal): SharingApi {
  return artifactsSharingMock() ? mockSharingApi(workspaceId) : httpSharingApi(workspaceId, guard, operation)
}

export function useSharingApi(workspaceId: string): SharingApi {
  return useMemo(() => artifactsSharingMock() ? mockSharingApi(workspaceId) : httpSharingApi(workspaceId), [workspaceId])
}

/** The server is asked only for a known human; the in-browser mock needs none. */
const canRead = (api: SharingApi, humanId: string | null) => api.mock || Boolean(humanId)

/** Without a bulk directory, request choices only for the selected member. */
export function useRecipientChoices(workspaceId: string, slug: string, kind: "page" | "folder", id: string, directory?: RecipientLevels | null) {
  const { humanId } = useSharingHuman()
  const api = useSharingApi(workspaceId)
  const check = !api.mock && Boolean(id) && directory !== null && directory?.[id] === undefined
  const query = useQuery({
    queryKey: [...sharingKeys.all(workspaceId), "recipient", humanId, kind, slug, id],
    enabled: check && Boolean(humanId),
    gcTime: 0, retry: false,
    queryFn: async ({ signal }) => {
      const path = kind === "page" ? `pages/${encodeURIComponent(slug)}/grants` : `page-folders/${encodeURIComponent(slug)}/acl`
      const params = new URLSearchParams({ workspace_id: workspaceId, recipient_options: "1", recipient_id: id })
      const body = await send(`/api/v1/${path}?${params}`, { signal })
      return recipientLevels(body)[id] ?? []
    },
  })
  return {
    levels: check ? query.error ? [] : query.data : directory?.[id],
    loading: check && query.isPending,
    error: check && query.isError,
  }
}

export function useAccess(workspaceId: string, item: LibraryItem | null) {
  const api = useSharingApi(workspaceId)
  const { humanId } = useSharingHuman()
  return useQuery({
    queryKey: sharingKeys.access(workspaceId, item?.slug ?? "", humanId ?? ""),
    queryFn: async ({ signal }) => api.accessDetails
      ? api.accessDetails(item!, signal)
      : { entries: await api.access(item!, signal), recipients: null },
    enabled: Boolean(workspaceId && item) && canRead(api, humanId),
    gcTime: 0, retry: false,
  })
}

export function useFolderSettings(workspaceId: string, slug: string | null) {
  const api = useSharingApi(workspaceId)
  const { humanId } = useSharingHuman()
  return useQuery({
    queryKey: sharingKeys.folder(workspaceId, slug ?? "", humanId ?? ""),
    queryFn: ({ signal }) => api.folderSettings(slug!, signal),
    enabled: Boolean(workspaceId && slug) && canRead(api, humanId),
    gcTime: 0, retry: false,
  })
}

export const SESSION_CHANGED = "Your session changed before this finished. Open it again to see where things stand."

/** Every write settles by re-reading sharing state and the page list. */
export function useSharingMutation<T, R>(workspaceId: string, run: (api: SharingApi, input: T) => Promise<R>, scope = "") {
  const api = useSharingApi(workspaceId)
  const { humanId, generation } = useSharingHuman()
  // Operations in flight. A new human, workspace or scope, or an unmounted
  // caller, aborts them: the guard refuses their next request and the abort
  // cancels the one in flight, including apiFetch's retry after a refresh.
  const running = useRef(new Set<AbortController>())
  useEffect(() => {
    const operations = running.current
    return () => { for (const operation of operations) operation.abort(); operations.clear() }
  }, [humanId, workspaceId, scope])
  // A caller that unmounts in the same tick as mutate() is gone before the
  // mutation starts: its operation is born retired and sends nothing (#4460).
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const qc = useQueryClient()
  return useMutation<R, Error, T>({
    retry: false,
    mutationFn: async input => {
      const started = generation.current
      const operation = new AbortController()
      if (!mounted.current) operation.abort()
      running.current.add(operation)
      const guard = () => { if (operation.signal.aborted || generation.current !== started) throw new SharingError(SESSION_CHANGED, 401) }
      try {
        const result = await run(api.mock ? api : guardedSharingApi(workspaceId, guard, operation.signal), input)
        guard()
        return result
      } catch (error) {
        guard()
        throw error
      } finally { running.current.delete(operation) }
    },
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: sharingKeys.all(workspaceId) })
      if (!api.mock) void qc.invalidateQueries({ queryKey: ["pages", workspaceId] })
    },
  })
}
