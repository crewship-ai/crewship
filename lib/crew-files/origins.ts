import { apiFetch } from "@/lib/api-fetch"

import { toCrewFileItem, type CrewFileItem } from "./api"
import { fileRequestError, networkFileError } from "./errors"

/**
 * An agent's files by where they came from (Harbor 4 explorer): this chat,
 * the agent's other chats, its routines, issues, schedules and webhooks.
 * The tree is built from the chats the reader may already open (GET
 * /agents/{id}/chats filters by the chat's audience) and their runs; the
 * bytes stay in the run and attachment folders, and the file routes still
 * decide every file. The origin never grants access.
 */

export type ChatKind = "direct" | "routine" | "issue" | "agent"

export interface OriginChat {
  id: string
  title: string
  kind: ChatKind
  origin: string | null
  startedAt: string
  lastAt: string
  /** The routine or issue that made this chat, when there is one. */
  source?: { kind: "routine" | "issue"; id: string; name: string; slug?: string } | null
}

export type RunStatus = "RUNNING" | "COMPLETED" | "FAILED" | "CANCELLED" | "TIMEOUT" | string

export interface OriginRun {
  id: string
  chatId: string | null
  status: RunStatus
  startedAt: string
  finishedAt?: string | null
}

export type OriginGroupId = "chats" | "routines" | "issues" | "auto"

/** One chat, routine, issue, schedule or webhook. */
export interface OriginInstance {
  key: string
  label: string
  /** "CLI", "From an agent", "Schedule", "Webhook": where a chat came from when it was not the web. */
  tag?: string
  chats: OriginChat[]
  lastAt: string
  /** The newest run failed (routines, schedules and webhooks). */
  failing?: boolean
}

export interface AgentOrigins {
  chats: OriginInstance[]
  routines: OriginInstance[]
  issues: OriginInstance[]
  auto: OriginInstance[]
}

export const ORIGIN_GROUPS: { id: OriginGroupId; label: string }[] = [
  { id: "chats", label: "Other chats" },
  { id: "routines", label: "Routines" },
  { id: "issues", label: "Issues" },
  { id: "auto", label: "Schedules & webhooks" },
]

const newestFirst = (a: { lastAt: string }, b: { lastAt: string }) => Date.parse(b.lastAt || "") - Date.parse(a.lastAt || "")

export const isFailed = (status: RunStatus | undefined) => status === "FAILED" || status === "TIMEOUT"

/** Sorts each chat into its origin; the open chat is "This chat" and never repeated. */
export function groupOrigins(chats: OriginChat[], runs: OriginRun[], currentChatId?: string | null): AgentOrigins {
  const latestRun = new Map<string, OriginRun>()
  for (const run of runs) {
    if (!run.chatId) continue
    const seen = latestRun.get(run.chatId)
    if (!seen || Date.parse(run.startedAt) > Date.parse(seen.startedAt)) latestRun.set(run.chatId, run)
  }
  const out: AgentOrigins = { chats: [], routines: [], issues: [], auto: [] }
  const routines = new Map<string, OriginInstance>()
  const issues = new Map<string, OriginInstance>()
  const auto = new Map<string, OriginInstance>()
  const into = (map: Map<string, OriginInstance>, key: string, make: () => Omit<OriginInstance, "chats" | "lastAt">, chat: OriginChat) => {
    const inst = map.get(key) ?? { ...make(), chats: [], lastAt: chat.lastAt }
    inst.chats.push(chat)
    if (Date.parse(chat.lastAt) > Date.parse(inst.lastAt)) inst.lastAt = chat.lastAt
    map.set(key, inst)
  }
  for (const chat of chats) {
    if (chat.id === currentChatId) continue
    if (chat.kind === "issue") {
      const src = chat.source?.kind === "issue" ? chat.source : null
      into(issues, src?.id ?? chat.id, () => ({ key: `issue:${src?.id ?? chat.id}`, label: src ? [src.slug, src.name].filter(Boolean).join(" · ") : chat.title }), chat)
    } else if (chat.kind === "routine" && chat.source?.kind === "routine") {
      const src = chat.source
      into(routines, src.id, () => ({ key: `routine:${src.id}`, label: src.name || src.slug || "Routine" }), chat)
    } else if (chat.kind === "routine") {
      // A schedule or a webhook without a routine: one row per name, its runs below it.
      const name = chat.title || (chat.origin === "WEBHOOK" ? "Webhook" : "Schedule")
      into(auto, `${chat.origin}:${name}`, () => ({ key: `auto:${chat.origin}:${name}`, label: name, tag: chat.origin === "WEBHOOK" ? "Webhook" : "Schedule" }), chat)
    } else {
      out.chats.push({
        key: `chat:${chat.id}`, label: chat.title, chats: [chat], lastAt: chat.lastAt,
        tag: chat.kind === "agent" ? "From an agent" : chat.origin === "CLI" ? "CLI" : undefined,
      })
    }
  }
  const withFailing = (list: OriginInstance[]) => list.map(inst => {
    const newest = [...inst.chats].sort(newestFirst)[0]
    return { ...inst, chats: [...inst.chats].sort(newestFirst), failing: isFailed(newest && latestRun.get(newest.id)?.status) }
  })
  out.chats.sort(newestFirst)
  out.routines = withFailing([...routines.values()]).sort(newestFirst)
  out.issues = [...issues.values()].sort(newestFirst)
  out.auto = withFailing([...auto.values()]).sort(newestFirst)
  return out
}

/** "Today 09:14", "Yesterday 17:20", "8 Dec 09:14": a run is named by when it ran, never by its id. */
export function whenLabel(iso: string, now: Date = new Date()): string {
  const t = new Date(iso)
  if (Number.isNaN(t.getTime())) return "Run"
  const time = t.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })
  const day = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  const days = Math.round((day(now) - day(t)) / 86_400_000)
  if (days === 0) return `Today ${time}`
  if (days === 1) return `Yesterday ${time}`
  const date = t.toLocaleDateString("en-GB", { day: "numeric", month: "short", ...(t.getFullYear() === now.getFullYear() ? {} : { year: "numeric" }) })
  return `${date} ${time}`
}

/** The craft app that opens a file from the explorer today (GridCraft for workbooks). */
export function craftAppOf(name: string): string | null {
  return /\.(xlsx|xlsm)$/i.test(name) ? "GridCraft" : null
}

// ── Reading ────────────────────────────────────────────────────────────────

async function getJSON(url: string, signal?: AbortSignal): Promise<{ body: unknown; total: number | null }> {
  let response: Response
  try {
    response = await apiFetch(url, { signal })
  } catch (error) {
    if (signal?.aborted) throw error
    throw networkFileError(error)
  }
  if (!response.ok) throw await fileRequestError(response, "read")
  const total = Number(response.headers.get("X-Total-Count"))
  return { body: await response.json(), total: Number.isFinite(total) && response.headers.has("X-Total-Count") ? total : null }
}

const str = (v: unknown) => (typeof v === "string" ? v : "")

export function toOriginChat(row: Record<string, unknown>): OriginChat {
  const src = row.source && typeof row.source === "object" ? row.source as Record<string, unknown> : null
  const kind = str(row.kind)
  return {
    id: str(row.id),
    title: str(row.title).trim() || "Untitled chat",
    kind: (["direct", "routine", "issue", "agent"].includes(kind) ? kind : "direct") as ChatKind,
    origin: str(row.origin) || null,
    startedAt: str(row.started_at),
    lastAt: str(row.last_activity_at) || str(row.started_at),
    source: src && (src.kind === "routine" || src.kind === "issue") ? { kind: src.kind, id: str(src.id), name: str(src.name), slug: str(src.slug) || undefined } : null,
  }
}

export function toOriginRun(row: Record<string, unknown>): OriginRun {
  return { id: str(row.id), chatId: str(row.chat_id) || null, status: str(row.status) || "COMPLETED", startedAt: str(row.started_at) || str(row.created_at), finishedAt: str(row.finished_at) || null }
}

export interface ChatPage { chats: OriginChat[]; total: number }

/** The agent's chats the reader may open, of the given kinds, newest first (at most 100). */
export async function listAgentChats(args: { workspaceId: string; agentId: string; kinds: ChatKind[]; signal?: AbortSignal }): Promise<ChatPage> {
  const url = `/api/v1/agents/${encodeURIComponent(args.agentId)}/chats?workspace_id=${encodeURIComponent(args.workspaceId)}&kind=${args.kinds.join(",")}&source=1&limit=100`
  const { body, total } = await getJSON(url, args.signal)
  const chats = (Array.isArray(body) ? body : []).map(row => toOriginChat(row as Record<string, unknown>)).filter(c => c.id)
  return { chats, total: total ?? chats.length }
}

/** The agent's runs, newest first; with chatId only that chat's (404 when the reader can't open the chat). */
export async function listAgentRuns(args: { workspaceId: string; agentId: string; chatId?: string; signal?: AbortSignal }): Promise<OriginRun[]> {
  const chat = args.chatId ? `&chat_id=${encodeURIComponent(args.chatId)}` : ""
  const { body } = await getJSON(`/api/v1/agents/${encodeURIComponent(args.agentId)}/runs?workspace_id=${encodeURIComponent(args.workspaceId)}${chat}`, args.signal)
  return (Array.isArray(body) ? body : []).map(row => toOriginRun(row as Record<string, unknown>)).filter(r => r.id)
}

/** Storage key of a chat's attachments, under the agent's home. */
export const attachmentsKey = (crewId: string, agentSlug: string, chatId: string) => `${crewId}/${agentSlug}/attachments/${chatId}`

// ── What the agent made in a chat ──────────────────────────────────────────

/** A file the agent made in a chat: the newest version, and the older ones, newest first. */
export interface ChatFile extends CrewFileItem {
  /** Its path in the chat's folder. */
  relPath: string
  versions: CrewFileItem[]
}

export interface ChatFolder {
  files: ChatFile[]
  /** The chat has more files than one listing returns. */
  truncated: boolean
}

/** The files the agent made in one chat, as one folder however many messages it took (404 when the reader can't open the chat). */
export async function listChatFiles(args: { workspaceId: string; agentId: string; chatId: string; hidden?: boolean; signal?: AbortSignal }): Promise<ChatFolder> {
  const { body } = await getJSON(`/api/v1/agents/${encodeURIComponent(args.agentId)}/chats/${encodeURIComponent(args.chatId)}/files?workspace_id=${encodeURIComponent(args.workspaceId)}${args.hidden ? "&hidden=true" : ""}`, args.signal)
  const answer = body && typeof body === "object" ? body as { files?: unknown; truncated?: unknown } : {}
  const rows = Array.isArray(answer.files) ? answer.files as Record<string, unknown>[] : []
  return {
    truncated: answer.truncated === true,
    files: rows.map(row => ({
      ...toCrewFileItem(row),
      relPath: str(row.rel_path) || str(row.name),
      versions: Array.isArray(row.versions) ? (row.versions as Record<string, unknown>[]).map(toCrewFileItem) : [],
    })).filter(file => file.path && file.name),
  }
}

const WORKING_FILE = /\.(sh|bash|zsh|fish|py|js|mjs|cjs|ts|rb|pl|php|ps1|bat|cmd|log|tmp|bak)$/i

/**
 * Splits what the agent made into results and the scripts and logs it worked
 * with. When there is nothing but scripts, the scripts are the result.
 */
export function splitWorkingFiles(files: ChatFile[]): { results: ChatFile[]; working: ChatFile[] } {
  const working = files.filter(f => WORKING_FILE.test(f.name))
  return working.length === files.length ? { results: files, working: [] } : { results: files.filter(f => !WORKING_FILE.test(f.name)), working }
}

// ── Chat attachments ───────────────────────────────────────────────────────

/** A file attached to a chat: a stored row (GET …/chats/{chatId}/attachments), on disk or by content address. */
export interface ChatAttachment {
  id: string
  chatId: string
  filename: string
  size: number
  contentType: string
  createdAt: string
  uploadedBy?: string
  /** "output": also a file in the agent's tree at `path` (relative to the agent); "blob": stored outside every container. */
  storage: "output" | "blob" | string
  path: string
  /** When the file was last saved in its Craft application; absent until it is edited there. `createdAt`/`size` stay the upload's. */
  modifiedAt?: string
  /** Who saved it last (a person's or an agent's name). */
  modifiedBy?: string
  /** The saved file's size in bytes, when the saved form is the file itself. */
  currentSize?: number
}

export function toChatAttachment(row: Record<string, unknown>, chatId: string): ChatAttachment {
  return {
    id: str(row.id), chatId, filename: str(row.filename) || "file", size: typeof row.size_bytes === "number" ? row.size_bytes : 0,
    contentType: str(row.content_type), createdAt: str(row.created_at), uploadedBy: str(row.uploaded_by_name) || undefined,
    storage: str(row.storage) || "output", path: str(row.path),
    modifiedAt: str(row.modified_at) || undefined, modifiedBy: str(row.modified_by_name) || undefined,
    currentSize: typeof row.current_size_bytes === "number" ? row.current_size_bytes : undefined,
  }
}

/** The chat's attachments the reader may see (the route checks the chat's audience), newest first. */
export async function listChatAttachments(args: { workspaceId: string; agentId: string; chatId: string; signal?: AbortSignal }): Promise<ChatAttachment[]> {
  const { body } = await getJSON(`/api/v1/agents/${encodeURIComponent(args.agentId)}/chats/${encodeURIComponent(args.chatId)}/attachments?workspace_id=${encodeURIComponent(args.workspaceId)}`, args.signal)
  return (Array.isArray(body) ? body : []).map(row => toChatAttachment(row as Record<string, unknown>, args.chatId)).filter(a => a.id)
}

/** Where one attachment downloads from: its latest version saved in its Craft application, or the upload itself with `original`. */
export const chatAttachmentHref = (workspaceId: string, agentId: string, chatId: string, attachmentId: string, version?: "original") =>
  `/api/v1/agents/${encodeURIComponent(agentId)}/chats/${encodeURIComponent(chatId)}/attachments/${encodeURIComponent(attachmentId)}?workspace_id=${encodeURIComponent(workspaceId)}${version ? `&version=${version}` : ""}`

/** Files in an older chat's attachments folder that no attachment row names (same name and size), so nothing is listed twice. */
export function looseAttachmentFiles<T extends { name: string; size: number; is_dir?: boolean }>(rows: ChatAttachment[], folder: T[] | null | undefined): T[] {
  const known = new Set(rows.map(r => `${r.filename}\u0000${r.size}`))
  return (folder ?? []).filter(f => !f.is_dir && !known.has(`${f.name}\u0000${f.size}`))
}
