import type { ArtifactFile } from "@/hooks/use-artifact-project"
import { dashboardName, parseDashboardCollection, parseDashboardManifest } from "./artifact-dashboard"
import { supportsPageApplications } from "./runtime-support"
import { validatePreview } from "./preview-runtime"
import { validViewerPrefs, type ViewerPrefs } from "./viewer-prefs"

/**
 * Interactive artifacts: a Project's own HTML and scripts run inside the fixed
 * Pages runtime bootstrap on a separate site (opaque sandbox, no Crewship
 * credential). The page reaches its data only through the private MessagePort
 * handed to that frame. This host-side broker validates every request and calls
 * the existing artifact data endpoints with the viewer's own session, so the
 * server's data authority decides each read and write.
 */
export const INTERACTIVE_REQUEST = "crewship.artifact.request/v1"
export const INTERACTIVE_RESPONSE = "crewship.artifact.response/v1"
export const INTERACTIVE_READY = "crewship.artifact.ready/v1"
export const INTERACTIVE_TYPED = "crewship.artifact.typed/v1"
export const INTERACTIVE_METHODS = ["data.get", "data.list", "data.batch", "viewer", "prefs.get", "prefs.set"] as const
export type InteractiveMethod = typeof INTERACTIVE_METHODS[number]

/** One batch is 1 MiB of documents on the server; the envelope gets a fixed 8 KiB. */
export const INTERACTIVE_MAX_REQUEST_BYTES = 1024 * 1024 + 8192
/** The server already bounds one collection response to 16 MiB. */
export const INTERACTIVE_MAX_RESPONSE_BYTES = 16 * 1024 * 1024
export const INTERACTIVE_MAX_IN_FLIGHT = 4
export const INTERACTIVE_MAX_BATCH_WRITES = 50
/** The bootstrap refuses code above 2 MiB. */
export const INTERACTIVE_MAX_SOURCE_BYTES = 2 * 1024 * 1024

export interface InteractiveDocument { id: string; version: number; value: Record<string, unknown>; updated_at: string; source_label: string }
export interface InteractiveCollection { collection: string; documents: InteractiveDocument[] }
export interface InteractiveWrite { id: string; ifVersion: number; value: Record<string, unknown> }
export interface InteractiveViewer { name: string }

/** What the broker may do for the page. Every call is the viewer's own server request. */
export interface InteractiveDataAccess {
  get(collection: string, signal: AbortSignal): Promise<InteractiveCollection>
  list(signal: AbortSignal): Promise<{ collections: { name: string; documents: number }[] }>
  batch(collection: string, documents: InteractiveWrite[], signal: AbortSignal): Promise<InteractiveCollection>
  viewer(): InteractiveViewer
  /**
   * The viewer's own preferences for this artifact (a filter, say), kept in
   * the host's browser storage only. Absent where the host keeps none.
   */
  prefs?: Pick<ViewerPrefs, "get" | "set">
}

export class InteractiveRequestError extends Error {
  constructor(message: string, readonly code: "invalid" | "forbidden" | "conflict" | "limit" | "unavailable" = "invalid") { super(message) }
}

const plainObject = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === "object" && !Array.isArray(value) && Object.getPrototypeOf(value) === Object.prototype
const byteLength = (value: unknown) => {
  try { return new TextEncoder().encode(JSON.stringify(value)).length } catch { return Infinity }
}

export interface InteractiveBrokerOptions {
  /** Collections declared by the shown version's dashboard.json. */
  collections: string[]
  /** The viewer's Edit right on the shown version. The server still decides. */
  canWrite: boolean
  onReady?: () => void
  /** Whether the person has something typed in the page and not saved. Never what, or where. */
  onTyped?: (typed: boolean) => void
}

/**
 * Listens only on its private port, never on window. Requests are an
 * allowlisted, size-bounded RPC; a stalled or hostile page cannot queue more
 * than INTERACTIVE_MAX_IN_FLIGHT server requests.
 */
export class InteractiveArtifactBroker {
  private closed = false
  private inFlight = 0
  private readonly abort = new AbortController()
  constructor(private readonly port: MessagePort, private readonly access: InteractiveDataAccess, private readonly options: InteractiveBrokerOptions) {
    port.onmessage = event => this.receive(event)
    port.start()
  }

  private receive(event: MessageEvent) {
    if (this.closed) return
    const message: unknown = event.data
    if (!plainObject(message)) return
    if (message.type === INTERACTIVE_READY && Object.keys(message).length === 1) { this.options.onReady?.(); return }
    if (message.type === INTERACTIVE_TYPED && Object.keys(message).length === 2 && typeof message.typed === "boolean") { this.options.onTyped?.(message.typed); return }
    if (message.type !== INTERACTIVE_REQUEST || !Number.isSafeInteger(message.id) || (message.id as number) < 1) return
    const id = message.id as number
    // A page must not hand the host further ports or transferables.
    if (event.ports.length) { this.reply(id, undefined, new InteractiveRequestError("Requests cannot carry ports.")); return }
    void this.handle(id, message)
  }

  /** The newest version may be read for a page that waits; what only that one declares is not this page's to know. */
  private declared({ collections }: Awaited<ReturnType<InteractiveDataAccess["list"]>>) {
    return { collections: collections.filter(({ name }) => this.options.collections.includes(name)) }
  }

  private reply(id: number, result: unknown, error?: InteractiveRequestError) {
    if (this.closed) return
    if (!error && byteLength(result) > INTERACTIVE_MAX_RESPONSE_BYTES) error = new InteractiveRequestError("The response exceeds the 16 MiB limit.", "limit")
    this.port.postMessage(error ? { type: INTERACTIVE_RESPONSE, id, error: error.message, code: error.code } : { type: INTERACTIVE_RESPONSE, id, result })
  }

  private validate(message: Record<string, unknown>): { method: InteractiveMethod; collection?: string; documents?: InteractiveWrite[]; prefs?: Record<string, unknown> } {
    if (byteLength(message) > INTERACTIVE_MAX_REQUEST_BYTES) throw new InteractiveRequestError("The request exceeds the 1 MiB batch limit.", "limit")
    const { params } = message
    const method = message.method as InteractiveMethod
    if (Object.keys(message).some(key => !["type", "id", "method", "params"].includes(key))) throw new InteractiveRequestError("Unsupported request.")
    if (typeof method !== "string" || !(INTERACTIVE_METHODS as readonly string[]).includes(method)) throw new InteractiveRequestError("Unsupported request.")
    if (!plainObject(params)) throw new InteractiveRequestError("Request parameters must be an object.")
    const allowed = method === "data.get" ? ["collection"] : method === "data.batch" ? ["collection", "documents"] : method === "prefs.set" ? ["value"] : []
    if (Object.keys(params).some(key => !allowed.includes(key))) throw new InteractiveRequestError("Unsupported request parameter.")
    if (method === "data.list" || method === "viewer" || method === "prefs.get") return { method }
    // Preferences are the viewer's own and stay in this browser, so they need no write right.
    if (method === "prefs.set") {
      const prefs = validViewerPrefs(params.value)
      if (!prefs) throw new InteractiveRequestError("Preferences are a flat object of at most 32 short keys with text, number, true/false or null values, up to 4 KiB.")
      return { method, prefs }
    }
    const collection = params.collection
    if (!dashboardName(collection) || !this.options.collections.includes(collection)) throw new InteractiveRequestError("This collection is not declared in dashboard.json.")
    if (method === "data.get") return { method, collection }
    if (!this.options.canWrite) throw new InteractiveRequestError("You can read this artifact but not change its data.", "forbidden")
    const documents = params.documents
    if (!Array.isArray(documents) || documents.length < 1 || documents.length > INTERACTIVE_MAX_BATCH_WRITES) throw new InteractiveRequestError(`A batch writes 1 to ${INTERACTIVE_MAX_BATCH_WRITES} documents.`)
    const ids = new Set<string>()
    const writes = documents.map(document => {
      if (!plainObject(document) || Object.keys(document).length !== 3 || !dashboardName(document.id) || ids.has(document.id) || !Number.isSafeInteger(document.ifVersion) || (document.ifVersion as number) < 0 || !plainObject(document.value))
        throw new InteractiveRequestError("Each document needs a unique id, an ifVersion (0 for new) and an object value.")
      ids.add(document.id)
      return { id: document.id, ifVersion: document.ifVersion as number, value: document.value }
    })
    return { method, collection, documents: writes }
  }

  private async handle(id: number, message: Record<string, unknown>) {
    let request: ReturnType<InteractiveArtifactBroker["validate"]>
    try {
      if (this.inFlight >= INTERACTIVE_MAX_IN_FLIGHT) throw new InteractiveRequestError("Too many requests at once. Wait for a reply before sending more.", "limit")
      request = this.validate(message)
    } catch (error) { this.reply(id, undefined, error instanceof InteractiveRequestError ? error : new InteractiveRequestError("Invalid request.")); return }
    this.inFlight++
    try {
      const signal = this.abort.signal
      const prefs = this.access.prefs
      if ((request.method === "prefs.get" || request.method === "prefs.set") && !prefs) throw new InteractiveRequestError("This viewer keeps no preferences here.", "unavailable")
      const result = request.method === "prefs.get" ? { value: prefs!.get() }
        : request.method === "prefs.set" ? { saved: prefs!.set(request.prefs!) }
        : request.method === "data.get" ? await this.access.get(request.collection!, signal)
        : request.method === "data.batch" ? await this.access.batch(request.collection!, request.documents!, signal)
        : request.method === "data.list" ? this.declared(await this.access.list(signal))
        : { name: this.access.viewer().name }
      this.reply(id, result)
    } catch (error) {
      this.reply(id, undefined, error instanceof InteractiveRequestError ? error : new InteractiveRequestError("The request failed.", "unavailable"))
    } finally { this.inFlight-- }
  }

  close() {
    this.closed = true
    this.abort.abort()
    this.port.onmessage = null
    this.port.close()
  }
}

type Fetcher = (input: string, init?: RequestInit) => Promise<Response>

function serverError(status: number, body: unknown): InteractiveRequestError {
  const code = plainObject(body) ? body.code : undefined
  if (status === 409 && code === "artifact_data_conflict") return new InteractiveRequestError("A document changed. Read it again before writing; nothing was overwritten.", "conflict")
  if (status === 409) return new InteractiveRequestError("This artifact changed. Reload to see the latest version.", "conflict")
  if (status === 413) return new InteractiveRequestError("Dataset limit exceeded. Existing data was retained.", "limit")
  if (status === 401 || status === 403) return new InteractiveRequestError("You do not have permission for this request.", "forbidden")
  if (status === 400) return new InteractiveRequestError("The server refused this request as invalid.")
  return new InteractiveRequestError("Data is unavailable right now.", "unavailable")
}

const projectDocuments = (raw: unknown, collection: string, codeVersion: number): InteractiveCollection => {
  const parsed = parseDashboardCollection(raw, collection, codeVersion)
  if (!parsed) throw new InteractiveRequestError("The server returned invalid data.", "unavailable")
  return { collection, documents: parsed.documents.map(({ id, version, value, updated_at, source_label }) => ({ id, version, value, updated_at, source_label })) }
}

/**
 * The broker's server side: the same endpoints the Dashboard preview and the
 * CLI use, with the viewer's session supplied by `fetcher` (apiFetch).
 */
export function createInteractiveDataAccess({ fetcher, workspaceId, pageId, codeVersion, readVersion = () => codeVersion, viewerName, prefs }: { fetcher: Fetcher; workspaceId: string; pageId: string; codeVersion: number
  /** The version whose collections are read: the newest one while this page waits for the person. Writes always name their own. */
  readVersion?: () => number; viewerName: () => string; prefs?: ViewerPrefs }): InteractiveDataAccess {
  const base = `/api/v1/pages/${encodeURIComponent("@" + pageId)}/artifact/data`
  const query = (version: number) => new URLSearchParams({ workspace_id: workspaceId, version: String(version) }).toString()
  const read = async (response: Response) => {
    let body: unknown = null
    try { body = await response.json() } catch { /* An empty or non-JSON error body. */ }
    if (!response.ok) throw serverError(response.status, body)
    return body
  }
  return {
    get: async (collection, signal) => {
      const version = readVersion()
      return projectDocuments(await read(await fetcher(`${base}/${encodeURIComponent(collection)}?${query(version)}`, { method: "GET", cache: "no-store", signal })), collection, version)
    },
    list: async signal => {
      const body = await read(await fetcher(`${base}?${query(readVersion())}`, { method: "GET", cache: "no-store", signal }))
      if (!plainObject(body) || !Array.isArray(body.collections)) throw new InteractiveRequestError("The server returned invalid data.", "unavailable")
      return { collections: body.collections.filter(plainObject).filter(item => dashboardName(item.name)).map(item => ({ name: item.name as string, documents: Number.isSafeInteger(item.documents) ? item.documents as number : 0 })) }
    },
    batch: async (collection, documents, signal) => projectDocuments(await read(await fetcher(`${base}/${encodeURIComponent(collection)}?${new URLSearchParams({ workspace_id: workspaceId })}`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ base_version: codeVersion, documents }), signal,
    })), collection, codeVersion),
    viewer: () => ({ name: viewerName().slice(0, 120) }),
    ...(prefs ? { prefs } : {}),
  }
}

/**
 * Runs inside the runtime frame before any author script. Keep it closure-free:
 * it is serialized with Function.prototype.toString.
 */
export function installInteractiveRuntime(config: { html: string; requestType: string; responseType: string; readyType: string; typedType: string; maxInFlight: number }): void {
  const scope = window as unknown as { __crewshipPagesPort?: MessagePort; crewship?: unknown }
  const port = scope.__crewshipPagesPort
  delete scope.__crewshipPagesPort
  if (!port) return
  const pending = new Map<number, { resolve: (value: unknown) => void; reject: (error: Error) => void }>()
  let next = 0
  port.addEventListener("message", event => {
    const message = event.data
    if (!message || message.type !== config.responseType) return
    const waiter = pending.get(message.id)
    if (!waiter) return
    pending.delete(message.id)
    if (typeof message.error === "string") waiter.reject(Object.assign(new Error(message.error), { code: message.code }))
    else waiter.resolve(message.result)
  })
  port.start()
  const call = (method: string, params: Record<string, unknown>) => new Promise((resolve, reject) => {
    if (pending.size >= config.maxInFlight) { reject(Object.assign(new Error("Too many requests at once. Wait for a reply before sending more."), { code: "limit" })); return }
    const id = ++next
    pending.set(id, { resolve, reject })
    try { port.postMessage({ type: config.requestType, id, method, params }) } catch (error) { pending.delete(id); reject(error) }
  })
  // Tells the host whether the person has something typed and not saved, so a new version can
  // wait for it. Only yes or no leaves the frame, and only for the person's own input events.
  type Field = Element & { value?: string; checked?: boolean; defaultValue?: string; defaultChecked?: boolean }
  const ticks = (field: Field) => field instanceof HTMLInputElement && (field.type === "checkbox" || field.type === "radio")
  const written = (field: Field) => ticks(field) ? String(field.checked) : (typeof field.value === "string" ? field.value : field.textContent ?? "").trim()
  const before = new WeakMap<Element, string>()
  const typed = new Map<Field, string>()
  let told = false, watch: ReturnType<typeof setInterval> | undefined
  const tell = () => {
    for (const [field, text] of Array.from(typed)) {
      if (written(field) === before.get(field)) { typed.delete(field); continue }
      typed.set(field, written(field))
      if (field.isConnected) continue
      // A page may draw its form again with the same answers in new elements, or keep them for later
      // without the form. They are typed until they are saved.
      const again = ticks(field) ? undefined : Array.from(document.querySelectorAll<Field>("input,textarea,select,[contenteditable]")).find(other => written(other) === text && !typed.has(other))
      if (again && text) { typed.delete(field); before.set(again, before.get(field) ?? ""); typed.set(again, text) }
    }
    // Scripts empty a form without an event, so it is looked at while it has something.
    if (typed.size && watch === undefined) watch = setInterval(tell, 500)
    if (!typed.size && watch !== undefined) { clearInterval(watch); watch = undefined }
    if (told === typed.size > 0) return
    told = !told
    port.postMessage({ type: config.typedType, typed: told })
  }
  const fieldOf = (event: Event): Field | undefined => {
    const target = event.composedPath()[0]
    if (!(target instanceof Element)) return
    return target.closest("input,textarea,select") ?? (target instanceof HTMLElement && target.isContentEditable ? target.closest("[contenteditable]") ?? target : undefined)
  }
  window.addEventListener("focusin", event => {
    const field = fieldOf(event)
    if (field && !typed.has(field)) before.set(field, written(field))
  }, true)
  window.addEventListener("input", event => {
    const field = event.isTrusted ? fieldOf(event) : undefined
    if (!field) return
    if (!before.has(field)) before.set(field, ticks(field) ? String(field.defaultChecked) : field.defaultValue ?? "")
    typed.set(field, written(field))
    tell()
  }, true)
  // What is surely in a saved document is not lost with the page, even when its field keeps it. In any
  // doubt a field stays unsaved: a version that waits for nothing costs a press, a lost answer cannot be undone.
  const saving = (documents: unknown) => {
    const values: { key: string; value: unknown }[] = []
    const collect = (key: string, value: unknown) => {
      if (Array.isArray(value)) value.forEach(item => collect(key, item))
      else if (value && typeof value === "object") Object.entries(value).forEach(([name, item]) => collect(name, item))
      else values.push({ key, value })
    }
    // Only what the documents hold: not their IDs, and never the name of a value.
    try { for (const document of JSON.parse(JSON.stringify(documents))) collect("", document.value) } catch { /* The call refuses it. */ }
    // A form that was drawn again is the new one from here on.
    tell()
    const fields = Array.from(new Set([...Array.from(document.querySelectorAll<Field>("input,textarea,select,[contenteditable]")), ...Array.from(typed.keys())]))
    const isIn = (field: Field) => {
      const names = [field.getAttribute("name"), field.id].filter(Boolean)
      const radio = field instanceof HTMLInputElement && field.type === "radio"
      const others = fields.filter(other => other !== field && !(radio && other instanceof HTMLInputElement && other.type === "radio" && other.name === field.name))
      // Its own value by name, when there is one such value and one such field.
      const own = values.filter(({ key }) => names.includes(key))
      if (own.length === 1 && !others.some(other => [other.getAttribute("name"), other.id].includes(own[0].key))) {
        const { value } = own[0]
        if (radio) return field.checked === true && value === field.value
        if (ticks(field)) return value === field.checked
        if ((typeof value === "string" || typeof value === "number") && String(value).trim() === written(field)) return true
      }
      // A tick, a number or nothing at all is the same in many places, so without the name it says nothing.
      const text = written(field)
      if (ticks(field) || !text || !Number.isNaN(Number(text))) return false
      const same = fields.filter(other => !ticks(other) && written(other) === text).length
      return same === 1 && values.some(({ value }) => typeof value === "string" && value.trim() === text)
    }
    const sent = Array.from(typed.keys()).filter(isIn).map(field => [field, written(field)] as const)
    return () => {
      for (const [field, value] of sent) if (typed.has(field)) before.set(field, value)
      tell()
    }
  }
  const data = Object.freeze({
    get: (collection: string) => call("data.get", { collection }),
    list: () => call("data.list", {}),
    batch: (collection: string, documents: unknown) => {
      const saved = saving(documents)
      return call("data.batch", { collection, documents }).then(result => { saved(); return result })
    },
  })
  // The viewer's own preferences for this artifact, kept by the host in its browser storage, never on the server.
  const prefs = Object.freeze({ get: () => call("prefs.get", {}), set: (value: unknown) => call("prefs.set", { value }) })
  Object.defineProperty(window, "crewship", { value: Object.freeze({ version: 1, data, prefs, viewer: () => call("viewer", {}) }), enumerable: false, configurable: false, writable: false })
  // The frame has one verified document. A followed link would replace it and
  // end the session, so only same-document fragment links navigate.
  document.addEventListener("click", event => {
    const link = event.target instanceof Element ? event.target.closest("a[href]") : null
    if (link && !(link.getAttribute("href") ?? "").startsWith("#")) event.preventDefault()
  }, true)
  const parsed = new DOMParser().parseFromString(config.html, "text/html")
  if (parsed.title) document.title = parsed.title
  for (const style of Array.from(parsed.head.querySelectorAll("style"))) document.head.append(document.importNode(style, true))
  const root = document.getElementById("root")
  if (root) root.remove()
  const imported: Node[] = []
  for (const node of [...Array.from(parsed.head.querySelectorAll("script")), ...Array.from(parsed.body.childNodes)]) {
    const copy = document.importNode(node, true)
    imported.push(copy)
    document.body.append(copy)
  }
  // Imported scripts are inert. Recreate inline ones in document order with the
  // bootstrap nonce; external sources are dropped (the runtime has no network).
  // Only author nodes are touched, never the bootstrap's own script.
  const nonce = (document.currentScript as HTMLScriptElement | null)?.nonce ?? ""
  const scripts: HTMLScriptElement[] = []
  for (const node of imported) {
    if (node instanceof HTMLScriptElement) scripts.push(node)
    else if (node instanceof Element) scripts.push(...Array.from(node.querySelectorAll("script")))
  }
  for (const old of scripts) {
    const type = (old.getAttribute("type") ?? "").trim().toLowerCase()
    if (old.hasAttribute("src") || !["", "text/javascript", "module"].includes(type)) { old.remove(); continue }
    const script = document.createElement("script")
    if (type === "module") script.type = "module"
    script.nonce = nonce
    script.textContent = old.textContent
    old.replaceWith(script)
  }
  port.postMessage({ type: config.readyType })
}

/** The bootstrap artifact for one screen. All CSS files apply, as in the static preview. */
export function interactiveArtifactSource(files: ArtifactFile[], path: string): { format: "crewship-page-preview/v1"; javascript: string; css: string; toolchain: string } {
  const file = files.find(candidate => candidate.path === path && candidate.media_type === "text/html")
  if (!file) throw new InteractiveRequestError("This screen is not part of the artifact.")
  const config = { html: file.content, requestType: INTERACTIVE_REQUEST, responseType: INTERACTIVE_RESPONSE, readyType: INTERACTIVE_READY, typedType: INTERACTIVE_TYPED, maxInFlight: INTERACTIVE_MAX_IN_FLIGHT }
  const javascript = `(${installInteractiveRuntime.toString()})(${JSON.stringify(config).replaceAll("<", "\\u003c")});`
  const css = files.filter(candidate => candidate.media_type === "text/css").map(candidate => candidate.content).join("\n")
  if (new TextEncoder().encode(javascript + css).length > INTERACTIVE_MAX_SOURCE_BYTES) throw new InteractiveRequestError("This screen exceeds the 2 MiB interactive limit.", "limit")
  return { format: "crewship-page-preview/v1", javascript, css, toolchain: "crewship-interactive-artifact/v1" }
}

export function interactiveRuntimeProblem(runtime: { runtime_url: string; development_same_origin: boolean }): string | null {
  if (!runtime.runtime_url) return "The server provided no separate application domain for this app. Ask an operator to check CREWSHIP_PAGE_RUNTIME_ORIGIN for this site."
  try {
    validateInteractiveRuntime(runtime.runtime_url, window.location.href, runtime.development_same_origin)
  } catch {
    return "The app runtime URL is invalid or does not use a separate application domain. Ask an operator to check CREWSHIP_PAGE_RUNTIME_ORIGIN."
  }
  if (!supportsPageApplications(navigator.userAgent)) return "This browser cannot run interactive apps. Open this artifact in desktop Chrome or Edge."
  return null
}

// A marker requests interactivity. Only the server can authorize it. These
// checks explain an omitted runtime without inferring which switch is off.
export function missingInteractiveRuntime(files: ArtifactFile[]): string | null {
  const marker = files.find(file => file.path === "interactive.json")
  if (!marker) return null
  if (marker.media_type !== "application/json" || new TextEncoder().encode(marker.content).length > 1024 ||
      !/^\s*\{\s*"schema_version"\s*:\s*1\s*\}\s*$/.test(marker.content)) {
    return 'This version has an invalid interactive.json. Ask the author to save it as application/json with only {"schema_version":1}.'
  }
  // An App that keeps no shared data needs no dashboard.json, or one with an empty list.
  const declared = files.find(file => file.path === "dashboard.json")
  if (declared && (declared.media_type !== "application/json" || !parseDashboardManifest(files, 0))) {
    return "This version has an invalid dashboard.json. Ask the author to correct the app’s data collections and save a new version."
  }
  return "The server did not enable interactive preview for this version. Ask an administrator to check artifact_interactive and artifact_dashboard_data for this workspace."
}

/** The same separate-site rule as Page applications. */
export function validateInteractiveRuntime(runtimeURL: string, studioURL: string, developmentSameOrigin: boolean) {
  validatePreview({ format: "crewship-page-preview/v1", javascript: "", css: "", toolchain: "" }, runtimeURL, studioURL, developmentSameOrigin)
}

/**
 * One frame, one document, one port. The first load of the runtime gets the
 * boot message and the private port; any later load means the frame navigated
 * away from the verified bootstrap and ends the session.
 */
export class InteractiveFrameSession {
  private broker: InteractiveArtifactBroker | null = null
  private loaded = false
  private ended = false
  constructor(private readonly artifact: ReturnType<typeof interactiveArtifactSource>, private readonly access: InteractiveDataAccess, private readonly options: InteractiveBrokerOptions) {}
  /** Returns false when the session ended (navigation or close). */
  load(target: Window | null | undefined): boolean {
    if (this.ended) return false
    if (this.loaded || !target) { this.close(); return false }
    this.loaded = true
    const channel = new MessageChannel()
    this.broker = new InteractiveArtifactBroker(channel.port1, this.access, this.options)
    // '*' is required for the opaque sandbox origin; the WindowProxy is the exact frame we created.
    target.postMessage({ type: "crewship.pages.boot/v1", artifact: this.artifact }, "*", [channel.port2])
    return true
  }
  close() { this.ended = true; this.broker?.close(); this.broker = null }
}
