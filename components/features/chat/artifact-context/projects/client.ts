import { apiFetch } from "@/lib/api-fetch"
import { checkApp, isAppKit, picturesOf } from "@/lib/pages/app-kit/check"
import { parseProposals, type Decision, type Proposals } from "@/lib/pages/artifact-proposals"
import { parseDrawing, type DrawingPreview } from "@/lib/pages/drawing-preview"
import { isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import type {
  ArtifactComment, ArtifactCommentReply, ArtifactCommentStatus, ArtifactErrorCode, ArtifactFile, ArtifactInteractiveRuntime, ArtifactManifest,
  ArtifactProjectSnapshot, ArtifactQuota, ArtifactVersionInfo, CreateArtifactCommentBody,
} from "./types"

/**
 * Client for the artifact project routes (pages/{slug}/artifact and its restore, share and comments).
 * Unlike the chat context client, callers need the reason a write failed (a
 * 409 shows a conflict banner, a 413 a quota notice), so failures throw a
 * typed ArtifactRequestError instead of collapsing into one status.
 */
export class ArtifactRequestError extends Error {
  status: number
  code: ArtifactErrorCode
  constructor(status: number, code: ArtifactErrorCode, message: string) {
    super(message)
    this.name = "ArtifactRequestError"
    this.status = status
    this.code = code
  }
}

const CODES: ArtifactErrorCode[] = ["artifact_version_conflict", "artifact_anchor_mismatch", "artifact_history_quota", "artifact_file_missing", "app_invalid", "app_files_missing", "stale_review", "review_required", "pages_limit", "forbidden", "not_found", "invalid", "unavailable"]
const GENERIC: Record<ArtifactErrorCode, string> = {
  artifact_version_conflict: "A newer version exists. Reload to see it.",
  artifact_anchor_mismatch: "The selected element changed. Pick it again.",
  artifact_history_quota: "Version history is full.",
  artifact_file_missing: "This file is missing from the server's storage.",
  app_invalid: "app.json is not valid.",
  app_files_missing: "This version shows files that are not attached to it. Attach them, then share the new version.",
  stale_review: "Who can open this artifact changed. Nothing was shared. Check the list and share again.",
  review_required: "This artifact is private. Check who can open it before you share it.",
  pages_limit: "This workspace has reached its page limit. Nothing was created.",
  forbidden: "You do not have access to this artifact.",
  not_found: "This artifact is not available.",
  invalid: "The request was not accepted.",
  unavailable: "The artifact service is unavailable. Try again.",
}

const object = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)
const str = (value: unknown): value is string => typeof value === "string"
const int = (value: unknown): value is number => Number.isSafeInteger(value) && (value as number) >= 0

function codeFor(status: number, body: unknown): ArtifactErrorCode {
  if (object(body) && CODES.includes(body.code as ArtifactErrorCode)) return body.code as ArtifactErrorCode
  if (status === 403 || status === 401) return "forbidden"
  if (status === 404) return "not_found"
  if (status === 400 || status === 422) return "invalid"
  return "unavailable"
}

const pagePath = (slug: string, rest: string, params: Record<string, string>) =>
  `/api/v1/pages/${encodeURIComponent(slug)}/artifact${rest}?${new URLSearchParams(params)}`

/** Shared by the Craft lease client: same error envelope, same typed failure. */
export async function artifactRequest<T>(url: string, parse: (body: unknown) => T | null, init: { method?: "GET" | "POST" | "PUT"; body?: unknown; signal?: AbortSignal; headers?: Record<string, string> } = {}): Promise<T> {
  let response: Response
  try {
    response = await apiFetch(url, init.body instanceof FormData
      // The browser names the boundary of the form itself.
      ? { method: init.method, headers: init.headers, body: init.body, signal: init.signal }
      : init.method === "POST" || init.method === "PUT"
      ? { method: init.method, headers: { ...init.headers, "content-type": "application/json" }, body: JSON.stringify(init.body), signal: init.signal }
      : { method: "GET", cache: "no-store", ...(init.headers ? { headers: init.headers } : {}), signal: init.signal })
  } catch (error) {
    if ((error as { name?: string })?.name === "AbortError") throw error
    throw new ArtifactRequestError(0, "unavailable", GENERIC.unavailable)
  }
  const body: unknown = await response.json().catch(() => undefined)
  if (!response.ok) {
    const code = codeFor(response.status, body)
    // Server messages are short, user-facing strings; anything else falls back to our copy.
    // An App lists every problem at once, one per line.
    const message = object(body) && str(body.error) && body.error.trim() && body.error.length <= (code === "app_invalid" || code === "app_files_missing" ? 16_384 : 300) ? body.error : GENERIC[code]
    throw new ArtifactRequestError(response.status, code, message)
  }
  const data = parse(body)
  if (data === null) throw new ArtifactRequestError(response.status, "invalid", "The server sent an unexpected answer.")
  return data
}

/* ---- snapshot parsing ---- */

const STATUSES: ArtifactCommentStatus[] = ["pending", "working", "answered", "needs_clarification"]

function parseFile(raw: unknown): ArtifactFile | null {
  return object(raw) && str(raw.path) && raw.path && str(raw.content) && str(raw.media_type) ? { path: raw.path, content: raw.content, media_type: raw.media_type } : null
}

const entry = (raw: Record<string, unknown>) => str(raw.entrypoint) ? raw.entrypoint : str(raw.entry_point) ? raw.entry_point : undefined
const restoredFrom = (raw: Record<string, unknown>) => int(raw.restored_from) || raw.restored_from === null ? { restored_from: raw.restored_from as number | null } : {}

function parseManifest(raw: unknown): ArtifactManifest | null {
  if (!object(raw) || !int(raw.version) || !Array.isArray(raw.files)) return null
  const entrypoint = entry(raw)
  if (!entrypoint) return null
  const files = raw.files.map(parseFile)
  if (files.some(file => file === null)) return null
  return {
    version: raw.version, entrypoint, files: files as ArtifactFile[],
    ...(str(raw.created_at) ? { created_at: raw.created_at } : {}),
    ...(str(raw.message) ? { message: raw.message } : {}),
    ...restoredFrom(raw),
  }
}

/** Only what the preview needs; where a file was copied from never reaches it. */
function parseVersionFile(raw: unknown): VersionFile | null {
  return object(raw) && str(raw.path) && raw.path && str(raw.sha256) && /^[0-9a-f]{64}$/.test(raw.sha256) && int(raw.size) && str(raw.media_type)
    ? { path: raw.path, sha256: raw.sha256, size: raw.size, media_type: raw.media_type, inline: raw.inline === true } : null
}

function parseVersion(raw: unknown): ArtifactVersionInfo | null {
  if (!object(raw) || !int(raw.version)) return null
  const entryPoint = entry(raw)
  return {
    version: raw.version,
    ...(entryPoint ? { entry_point: entryPoint } : {}),
    ...(str(raw.message) ? { message: raw.message } : {}),
    ...(str(raw.actor) ? { actor: raw.actor } : {}),
    ...(str(raw.created_at) ? { created_at: raw.created_at } : {}),
    ...restoredFrom(raw),
  }
}

function parseReply(raw: unknown): ArtifactCommentReply | null {
  if (!object(raw) || !str(raw.text) || !int(raw.version)) return null
  return { text: raw.text, version: raw.version, ...(str(raw.author) ? { author: raw.author } : {}), ...(str(raw.created_at) ? { created_at: raw.created_at } : {}) }
}

export function parseArtifactComment(raw: unknown): ArtifactComment | null {
  if (!object(raw) || !str(raw.id) || !raw.id || !int(raw.version) || !str(raw.path) || !str(raw.text)) return null
  const replies = Array.isArray(raw.replies) ? raw.replies.map(parseReply).filter((reply): reply is ArtifactCommentReply => reply !== null) : undefined
  return {
    id: raw.id, version: raw.version, path: raw.path,
    selector: str(raw.selector) ? raw.selector : "", quote: str(raw.quote) ? raw.quote : "", text: raw.text,
    ...(str(raw.author) ? { author: raw.author } : {}),
    ...(str(raw.task_id) ? { task_id: raw.task_id } : {}),
    ...(typeof raw.delivery_retryable === "boolean" ? { delivery_retryable: raw.delivery_retryable } : {}),
    ...(str(raw.created_at) ? { created_at: raw.created_at } : {}),
    ...(STATUSES.includes(raw.status as ArtifactCommentStatus) ? { status: raw.status as ArtifactCommentStatus } : {}),
    ...(int(raw.answered_version) ? { answered_version: raw.answered_version } : {}),
    ...(replies ? { replies } : {}),
  }
}

function parseQuota(raw: unknown): ArtifactQuota | undefined {
  if (!object(raw) || !int(raw.used_bytes) || !int(raw.limit_bytes) || typeof raw.warning !== "boolean") return undefined
  return { used_bytes: raw.used_bytes, limit_bytes: raw.limit_bytes, warning: raw.warning, ...(str(raw.retention) ? { retention: raw.retention } : {}) }
}

/** The runtime the server advertises for an interactive Project; anything not in that exact shape is dropped. */
export function parseInteractive(raw: unknown): ArtifactInteractiveRuntime | undefined {
  if (!object(raw) || !str(raw.runtime_url) || typeof raw.development_same_origin !== "boolean" || !Array.isArray(raw.collections) || !raw.collections.every(str)) return undefined
  return { runtime_url: raw.runtime_url, development_same_origin: raw.development_same_origin, collections: [...raw.collections], ...(raw.viewer_filters === true ? { viewer_filters: true as const } : {}) }
}

/** Validates the required fields and drops any optional one with the wrong type, so the UI never renders a guess. */
export function parseArtifactProject(raw: unknown): ArtifactProjectSnapshot | null {
  if (!object(raw) || !str(raw.page_id) || !raw.page_id || typeof raw.can_write !== "boolean" || !int(raw.latest_version) || !int(raw.shared_version)) return null
  const manifest = parseManifest(raw.manifest)
  if (!manifest) return null
  const origin = raw.origin === null ? null : object(raw.origin) && str(raw.origin.chat_id) && str(raw.origin.agent_id) ? { chat_id: raw.origin.chat_id, agent_id: raw.origin.agent_id } : undefined
  const quota = parseQuota(raw.quota)
  const interactive = parseInteractive(raw.interactive)
  return {
    page_id: raw.page_id,
    ...(raw.artifact_kind === "slides" ? { artifact_kind: "slides" as const } : {}),
    ...(interactive ? { interactive } : {}),
    ...(str(raw.name) && raw.name.trim() ? { name: raw.name } : {}),
    ...(str(raw.slug) && raw.slug ? { slug: raw.slug } : {}),
    ...(origin !== undefined ? { origin } : {}),
    ...(typeof raw.enabled === "boolean" ? { enabled: raw.enabled } : {}),
    can_write: raw.can_write,
    ...Object.fromEntries(["can_share","can_restore","can_send_to_agent","can_comment","private_audience"].filter(key=>typeof raw[key]==="boolean").map(key=>[key,raw[key]])),
    latest_version: raw.latest_version,
    shared_version: raw.shared_version,
    manifest,
    ...(Array.isArray(raw.attached_files) ? { attached_files: raw.attached_files.map(parseVersionFile).filter((f): f is VersionFile => f !== null) } : {}),
    versions: Array.isArray(raw.versions) ? raw.versions.map(parseVersion).filter((v): v is ArtifactVersionInfo => v !== null) : [],
    ...(quota ? { quota } : {}),
    comments: Array.isArray(raw.comments) ? raw.comments.map(parseArtifactComment).filter((c): c is ArtifactComment => c !== null) : [],
  }
}

/* ---- calls ---- */

/** A missing route or any failure reads as "off": the surface stays hidden rather than erroring. */
/** `dashboards`: Dashboard data is on too. A server that does not say leaves it off. */
export interface ArtifactAvailability { enabled: boolean; dashboards: boolean }

export async function fetchArtifactAvailability(workspaceId: string, signal?: AbortSignal): Promise<ArtifactAvailability> {
  try {
    return await artifactRequest(`/api/v1/pages/artifacts/availability?${new URLSearchParams({ workspace_id: workspaceId })}`, body => ({ enabled: object(body) && body.enabled === true, dashboards: object(body) && body.enabled === true && body.dashboards === true }), { signal })
  } catch (error) {
    if ((error as { name?: string })?.name === "AbortError") throw error
    return { enabled: false, dashboards: false }
  }
}

export function artifactFileUrl(workspaceId: string, slug: string, version: number, sha256: string): string {
  return pagePath(slug, `/files/${sha256}`, { workspace_id: workspaceId, version: String(version) })
}

/** One file's bytes. The server checks access on every read, so the browser may keep a copy but always asks first. */
export const fetchArtifactFile = (workspaceId: string, slug: string, version: number, sha256: string, signal?: AbortSignal): Promise<ArrayBuffer> =>
  fetchArtifactBytes(artifactFileUrl(workspaceId, slug, version, sha256), signal)

export async function fetchArtifactBytes(url: string, signal?: AbortSignal): Promise<ArrayBuffer> {
  const response = await apiFetch(url, { signal })
  if (!response.ok) { const code = codeFor(response.status, await response.json().catch(() => undefined)); throw new ArtifactRequestError(response.status, code, GENERIC[code]) }
  return response.arrayBuffer()
}

const photosPath = (collection: string, document: string) => `/data/${encodeURIComponent(collection)}/${encodeURIComponent(document)}/photos/`

/** One copy of a photo the server keeps beside a row. */
export const entryPhotoUrl = (workspaceId: string, slug: string, version: number, collection: string, document: string, sha256: string): string =>
  pagePath(slug, photosPath(collection, document) + sha256, { workspace_id: workspaceId, version: String(version) })

/** Lets clients see a row with its photos, or stops it. `version` is the row as the person saw it. */
export function showEntryPhotos(workspaceId: string, slug: string, collection: string, document: string, body: { version: number; shown: boolean }): Promise<boolean> {
  return artifactRequest(pagePath(slug, photosPath(collection, document) + "show", { workspace_id: workspaceId }), raw => object(raw) && raw.photos_shown === body.shown ? true : null, { method: "POST", body })
}

/** Lets clients see all rows of a chart as `digest` names them, or hides all of them. */
export function showEntrySet(workspaceId: string, slug: string, collection: string, body: { digest: string; shown: boolean }): Promise<boolean> {
  return artifactRequest(pagePath(slug, `/data/${encodeURIComponent(collection)}/show`, { workspace_id: workspaceId }), raw => object(raw) && raw.shown === body.shown ? true : null, { method: "POST", body })
}

/** What waits for the owner of the App, as far as this person may read it. */
export const fetchProposals = (workspaceId: string, slug: string, version: number, signal?: AbortSignal): Promise<Proposals> =>
  artifactRequest(pagePath(slug, "/proposals", { workspace_id: workspaceId, version: String(version) }), parseProposals, { signal })

/** One copy of a photo that waits. */
export const proposalPhotoUrl = (workspaceId: string, slug: string, version: number, proposal: string, sha256: string): string =>
  pagePath(slug, `/proposals/${encodeURIComponent(proposal)}/photos/${sha256}`, { workspace_id: workspaceId, version: String(version) })

/** Carries out what the owner decided about one proposal. */
export const decideProposal = (workspaceId: string, slug: string, proposal: string, decision: Decision): Promise<true> =>
  artifactRequest(pagePath(slug, `/proposals/${encodeURIComponent(proposal)}`, { workspace_id: workspaceId }), raw => object(raw) && raw.decided === true ? true as const : null, { method: "POST", body: { decision } })

/** Adds one photo behind those of a row. status 0: there was no answer. The same file sent again adds nothing. */
export async function addEntryPhoto(workspaceId: string, slug: string, version: number, collection: string, document: string, file: Blob, name: string, signal: AbortSignal): Promise<{ status: number; code: string; after?: number }> {
  const form = new FormData()
  // The change comes first, so that the server can refuse before the photo arrives.
  form.append("change", JSON.stringify({ version, alt: "" }))
  form.append("file", file, name)
  try {
    const response = await apiFetch(pagePath(slug, photosPath(collection, document) + "add", { workspace_id: workspaceId }), { method: "POST", body: form, signal })
    if (response.ok) return { status: response.status, code: "" }
    const body: unknown = await response.json().catch(() => undefined)
    const after = Number(response.headers.get("Retry-After"))
    return { status: response.status, code: object(body) && str(body.code) ? body.code : "", ...(after > 0 ? { after } : {}) }
  } catch { return { status: 0, code: "" } }
}

/** Takes one photo from a row. `version` is the row as the person saw it. */
export async function removeEntryPhoto(workspaceId: string, slug: string, collection: string, document: string, sha256: string, version: number): Promise<number> {
  try {
    return (await apiFetch(pagePath(slug, photosPath(collection, document) + sha256, { workspace_id: workspaceId, row_version: String(version) }), { method: "DELETE" })).status
  } catch { return 0 }
}

const drawingUrl = (workspaceId: string, slug: string, version: number, path: string, pdf?: string) =>
  pagePath(slug, "/drawing", { workspace_id: workspaceId, version: String(version), path, ...(pdf ? { pdf } : {}) })

/** The PDF of a drawing, by its digest: never another one than the reader was told about. */
export const artifactDrawingUrl = (workspaceId: string, slug: string, version: number, path: string, pdf: string): string => drawingUrl(workspaceId, slug, version, path, pdf)

export const fetchArtifactDrawing = (workspaceId: string, slug: string, version: number, path: string, signal?: AbortSignal): Promise<DrawingPreview> =>
  artifactRequest(drawingUrl(workspaceId, slug, version, path), parseDrawing, { signal })

export function fetchArtifactProject(workspaceId: string, slug: string, version?: number, signal?: AbortSignal): Promise<ArtifactProjectSnapshot> {
  const params: Record<string, string> = { workspace_id: workspaceId }
  if (version !== undefined) params.version = String(version)
  return artifactRequest(pagePath(slug, "", params), parseArtifactProject, { signal })
}

export interface SourceFile { path: string; size: number; entry: boolean; code: boolean }
export interface ShareContents {
  /** Every source file: readers get them all, whether the App opens them or not. */
  source: SourceFile[]
  /** The attached files. */
  files: VersionFile[]
  /** An App made of blocks that shows live data. */
  live: boolean
  /** Attached files the App shows as pictures although the server found something else in them. */
  notPictures: string[]
}

/** Plain code by its name. It can contain data too; anything else is likelier to, so it is named openly. The CLI uses the same list (artifactSourceIsCode). */
const CODE_FILE = /\.(html?|css|[cm]?js|jsx|tsx?)$/i

/**
 * What readers get with one version. A list with anything unreadable or
 * missing in it is an error, never a shorter list.
 */
export function fetchShareContents(workspaceId: string, slug: string, version: number, signal?: AbortSignal): Promise<ShareContents> {
  return artifactRequest(pagePath(slug, "", { workspace_id: workspaceId, version: String(version) }), raw => {
    if (!object(raw) || !object(raw.manifest) || raw.manifest.version !== version || !Array.isArray(raw.attached_files)) return null
    const files = raw.attached_files.map(parseVersionFile)
    if (!files.every((file): file is VersionFile => file !== null)) return null
    const manifest = parseManifest(raw.manifest)
    if (!manifest || new Set(manifest.files.map(file => file.path)).size !== manifest.files.length || !manifest.files.some(file => file.path === manifest.entrypoint)) return null
    const source = manifest.files.map(({ path, content }) => ({ path, size: new TextEncoder().encode(content).length, entry: path === manifest.entrypoint, code: CODE_FILE.test(path) }))
    if (!isAppKit(manifest)) return { source, files, live: false, notPictures: [] }
    const { app } = checkApp(manifest.files)
    const pictures = new Set([...(app?.logo ? [app.logo.file] : []), ...(app?.screens.flatMap(item => picturesOf(item.blocks)) ?? [])])
    return { source, files, live: manifest.files.some(file => file.path === "dashboard.json"), notPictures: files.filter(file => pictures.has(file.path) && !isVersionImage(file)).map(file => file.path) }
  }, { signal })
}

export function restoreArtifactVersion(workspaceId: string, slug: string, body: { base_version: number; version: number }): Promise<{ version: number; actor?: string }> {
  return artifactRequest(pagePath(slug, "/restore", { workspace_id: workspaceId }), raw => object(raw) && int(raw.version) ? { version: raw.version, ...(str(raw.actor) ? { actor: raw.actor } : {}) } : null, { method: "POST", body })
}

/**
 * Sends a file from this device as a new version: to `path`, in the place of
 * the one that is there, or with `show` as a new file that the App shows. The
 * server then makes the path from the name in `path`.
 */
export async function uploadArtifactFile(workspaceId: string, slug: string, change: { base_version: number; path: string; message: string; show?: { title: string; after?: string } }, file: Blob, signal?: AbortSignal): Promise<{ status: number; code: string; version?: number; clients?: boolean; screen?: string; model?: string }> {
  const { path, ...rest } = change, form = new FormData()
  // The change comes first, so that the server can refuse before the file arrives.
  form.append("change", JSON.stringify({ ...rest, add: [{ path }] }))
  form.append("file", file)
  try {
    const response = await apiFetch(pagePath(slug, "/files", { workspace_id: workspaceId }), { method: "POST", body: form, signal })
    const body: unknown = await response.json().catch(() => undefined)
    const { status } = response
    if (!response.ok) return { status, code: object(body) && str(body.code) ? body.code : "" }
    if (!object(body) || !int(body.version)) return { status, code: "" }
    return { status, code: "", version: body.version, ...(body.has_clients === true && { clients: true }), ...(str(body.screen) && body.screen && { screen: body.screen }), ...(str(body.model_problem) && body.model_problem && { model: body.model_problem }) }
  } catch { return { status: 0, code: "" } }
}

/** One share: a private artifact needs `confirm` with the token of the list that was read. */
export interface ShareArtifactBody { base_version: number; version: number; confirm?: true; review_token?: string; keep_public_links?: boolean; keep_client_links?: boolean }
export interface ShareOpeningLink { label: string; expiresAt: string }
export interface ShareOpeningSubject { type: "user" | "crew" | "agent"; label: string; sees: "shared" | "latest" | ""; canEdit: boolean; canComment: boolean; viaFolder: boolean }
/** Who can open the artifact once this version is shared. */
export interface ShareOpening {
  endsPrivate: boolean; version: number; latestVersion: number; subjects: ShareOpeningSubject[]; withheldCrews: boolean; withheldCanEdit: boolean
  folder: string; folderAgents: "none" | "read" | "propose"; publicLinks: ShareOpeningLink[]; clientLinks: ShareOpeningLink[]; reviewToken: string
}

const named = (value: unknown): value is string => str(value) && value.trim() !== ""
const optionalDate = (value: unknown) => value === undefined || str(value) && !Number.isNaN(Date.parse(value))

/** Null for anything but the whole answer to exactly this question: a gap could be somebody the person would not be told about. */
function parseShareOpening(raw: unknown, asked: ShareArtifactBody): ShareOpening | null {
  if (!object(raw) || raw.version !== asked.version || raw.latest_version !== asked.base_version
    || raw.keep_public_links !== Boolean(asked.keep_public_links) || raw.keep_client_links !== Boolean(asked.keep_client_links)
    || typeof raw.ends_private !== "boolean" || typeof raw.withheld_crews !== "boolean" || typeof raw.withheld_can_edit !== "boolean" || raw.withheld_can_edit && !raw.withheld_crews
    || raw.folder !== undefined && !named(raw.folder)
    || !Array.isArray(raw.subjects) || !Array.isArray(raw.public_links) || !Array.isArray(raw.client_links)) return null
  const { folder_agents: folderAgents } = raw
  if (folderAgents !== "none" && folderAgents !== "read" && folderAgents !== "propose") return null
  const subjects: ShareOpeningSubject[] = []
  for (const row of raw.subjects as unknown[]) {
    if (!object(row) || !named(row.label) || typeof row.can_edit !== "boolean" || typeof row.can_comment !== "boolean" || typeof row.via_folder !== "boolean"
      || row.subject_type !== "agent" && row.can_edit && !row.can_comment) return null
    const { subject_type: type, sees } = row
    if (type === "user") {
      // Whoever edits sees the latest version, everyone else the shared one.
      if (sees !== "shared" && sees !== "latest" || row.can_edit !== (sees === "latest")) return null
    } else if (type !== "crew" && type !== "agent" || sees !== undefined) return null
    subjects.push({ type, label: row.label, sees: sees ?? "", canEdit: row.can_edit, canComment: row.can_comment, viaFolder: row.via_folder })
  }
  const links = (rows: unknown[], needsName: boolean) => {
    const read: ShareOpeningLink[] = []
    for (const row of rows) {
      if (!object(row) || !(named(row.label) || !needsName && row.label === undefined) || !optionalDate(row.expires_at)) return null
      read.push({ label: str(row.label) ? row.label : "", expiresAt: str(row.expires_at) ? row.expires_at : "" })
    }
    return read
  }
  // A public link has no name, and not always an end.
  const publicLinks = links(raw.public_links, false), clientLinks = links(raw.client_links, true)
  if (!publicLinks || !clientLinks) return null
  if (raw.ends_private ? !named(raw.review_token) : raw.withheld_crews || subjects.length + publicLinks.length + clientLinks.length > 0) return null
  return { endsPrivate: raw.ends_private, version: asked.version, latestVersion: asked.base_version, subjects, withheldCrews: raw.withheld_crews, withheldCanEdit: raw.withheld_can_edit,
    folder: raw.folder ?? "", folderAgents, publicLinks, clientLinks, reviewToken: str(raw.review_token) ? raw.review_token : "" }
}

/** Shares nothing. */
export function previewArtifactShare(workspaceId: string, slug: string, body: Omit<ShareArtifactBody, "confirm" | "review_token">, signal?: AbortSignal): Promise<ShareOpening> {
  return artifactRequest(pagePath(slug, "/share", { workspace_id: workspaceId }), raw => parseShareOpening(raw, body), { method: "POST", body: { ...body, dry_run: true }, signal })
}

export function shareArtifactVersion(workspaceId: string, slug: string, body: ShareArtifactBody): Promise<{ shared_version: number; url?: string }> {
  return artifactRequest(pagePath(slug, "/share", { workspace_id: workspaceId }), raw => object(raw) && int(raw.shared_version) ? { shared_version: raw.shared_version, ...(str(raw.url) ? { url: raw.url } : {}) } : null, { method: "POST", body })
}

export function createArtifactComment(workspaceId: string, slug: string, body: CreateArtifactCommentBody): Promise<ArtifactComment> {
  return artifactRequest(pagePath(slug, "/comments", { workspace_id: workspaceId }), parseArtifactComment, { method: "POST", body })
}
