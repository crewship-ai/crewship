import { drawnTimeout } from "./drawn-timeout"
import { randomUUIDv4 } from "../random-id"
import { isSheetStructureField } from "./sheet-fidelity"
import { SHEET_ADOPT_VERSION_CAPABILITY, SHEET_HEAD_RANGES_CAPABILITY, SHEET_PRESENCE_TRUNCATED_CAPABILITY, SHEET_SUPPORTED_CAPABILITIES, type MergedSheetSave, type SheetPresence, type SheetRealtimeCapability } from "./sheet-realtime"
import type { SheetMergedAdopted } from "./native-editor-port"
// GridCraft editor ↔ host, mooring protocol 2: the workbook
// file (.xlsx or .xlsm) is the source of truth. The host opens the stored file as it is
// and stores what the editor saves; there is no native JSON, no re-export after open and
// no snapshot proof. Every message has an exact key set; anything else closes the port.
// An editor error carries a machine code (chosen messages) and a text that may quote the
// workbook: the text never leaves this file.
import { sheetTouched, type SheetTouched } from "./gridcraft-replay"
import { verifyEditorHello, transferEditorPort, record, type CapabilityWindow, type WindowEnvelope } from "./channel"
import { countsInput } from "./gridcraft-input-builds"
import { engineBuildToken, nativeWriteAccessMs, savedRevisionToken, NATIVE_EXECUTE_COMMANDS, NATIVE_EXECUTE_MAX_BYTES, NATIVE_EXECUTE_MAX_COMMANDS, NATIVE_HELD_INPUT_DROPPED, type NativeEditAttempt, type NativeExecuteCommand, type NativeExecuteConflict, type NativeExecuteOptions, type NativeExecuteResult, NATIVE_EXECUTE_MAX_CONFLICTS, validExecuteLabel, type NativeHeldInputDropped, type NativeStructuredPort } from "./native-editor-port"

export const GRIDCRAFT_PROTOCOL = 2
/** The engine's own bound (upstream MAX_OPEN_BYTES); the server keeps a smaller upload limit. */
export const GRIDCRAFT_MAX_FILE_BYTES = 512 * 1024 * 1024
export const GRIDCRAFT_MAX_UNANSWERED_SAVES = 4
export const GRIDCRAFT_SAVE_FAILURES = ["conflict", "too_large", "forbidden", "failed"] as const
export type GridcraftSaveFailure = (typeof GRIDCRAFT_SAVE_FAILURES)[number]
export type GridcraftFormat = "xlsx" | "xlsm"
export interface GridcraftWarning { code: string; count: number }
export interface GridcraftFidelityPart extends GridcraftWarning { part?: string; element?: string; check?: string }
export interface GridcraftOpened { document: string; revision: string; format: GridcraftFormat; calculated: boolean; warnings: GridcraftWarning[] }
export interface GridcraftSavedFile { requestId: string; document: string; revision: string; name: string; format: GridcraftFormat; bytes: Uint8Array; source: "host" | "editor"; /** The cells the person changed since the saved version, or unknown; absent when the editor does not say. */ touched?: SheetTouched }
/** The editor would not write the file: fidelity_loss names what it would drop, by part and count (no content). */
export class GridcraftSaveRefused extends Error {
  /** `bytes`: with fidelity_loss, the file as it would be written. Only for a local draft, never a save. */
  constructor(readonly code: string, readonly parts: GridcraftFidelityPart[], readonly bytes?: Uint8Array) { super(code); this.name = "GridcraftSaveRefused" }
}
/** The workbook with the input handled so far, for a local copy only. `complete`: no typed input is missing in it. */
export interface GridcraftCopy { document: string; revision: string; format: GridcraftFormat; bytes: Uint8Array; touched?: string[] | "unknown"; complete: boolean }
export interface GridcraftSaveRefusal { requestId: string; revision: string; code: string; parts: GridcraftFidelityPart[]; bytes?: Uint8Array }
export interface GridcraftPortOptions {
  bundle: string
  frame: CapabilityWindow
  createChannel?(): { port1: NativeStructuredPort; port2: unknown }
  /** `calculated`: the editor has calculated every value itself since the open; absent from an older editor. */
  onChanged(change: { document: string; revision: string; dirty: boolean; calculated?: boolean }): void
  onDirty?(dirty: boolean): void
  /** A save the person started in the editor (Ctrl+S, menu): store it, then ack or saveFailed. */
  onSave(file: GridcraftSavedFile): void
  /** An editor-started save the editor then refused (fidelity_loss: it would drop parts of the workbook). */
  onSaveRefused?(refusal: GridcraftSaveRefusal): void
  /** PDF, CSV and other exports: offered for download, never stored as a version. */
  onExport?(file: { name: string; bytes: Uint8Array }): void
  onError(reason: string): void
  /** build: the engine build the editor runs; absent in a development build. */
  onReady?(version: string, build?: string, capabilities?: readonly SheetRealtimeCapability[]): void
  onEditAttempt?(kind: NativeEditAttempt): void
  onHeldInputDropped?(reason: NativeHeldInputDropped): void
  /** Typed input is waiting to go into the workbook, or none is any more. Only from an editor that counts it. */
  onInput?(waiting: boolean): void
  /** Typed text a lock kept that can no longer be written where it was typed. It is in no cell. */
  onUnwritten?(text: string): void
  /** Deadline of access and execute requests; open and save take their own. */
  timeoutMs?: number
  /** Whether the browser draws the editor now: no deadline runs while it does not. */
  drawn?(): boolean
}
export interface GridcraftPort {
  loaded(): void
  handleWindowMessage(event: WindowEnvelope): boolean
  open(file: { name: string; bytes: Uint8Array }, options: { calculate: boolean; autoFit: boolean }, signal: AbortSignal, timeoutMs: number): Promise<GridcraftOpened>
  requestSave(signal: AbortSignal, timeoutMs: number): Promise<GridcraftSavedFile>
  /** The editor gives out copies (`requestCopy`). */
  readonly copies: boolean
  requestCopy(signal: AbortSignal, timeoutMs: number): Promise<GridcraftCopy>
  ack(requestId: string, version: string): boolean
  saveFailed(requestId: string, code: GridcraftSaveFailure): boolean
  setReadOnly(readOnly: boolean, signal: AbortSignal): Promise<boolean>
  /** As in the native port: how long the editor has to turn writable. */
  readonly writeAccessMs: number
  adoptMerged(save: MergedSheetSave, captureId: string, signal: AbortSignal, timeoutMs?: number): Promise<SheetMergedAdopted>
  /**
   * Adopt the next version the server saved from the editor's saved one with an official structural
   * command (craft.agent_version, mode adopt_bytes). The person's unsaved cells stay on top. Rejects with
   * the editor's code (stale_base, busy, not_replayable, open_failed, too_large) when it kept what it had;
   * the host then offers a reload, nothing is lost.
   */
  adoptVersion(version: string, bytes: Uint8Array, signal: AbortSignal, timeoutMs?: number): Promise<SheetVersionAdopted>
  setPresence(actors: SheetPresence[], reducedMotion: boolean, truncated?: boolean): void
  execute(commands: NativeExecuteCommand[], options: NativeExecuteOptions, signal: AbortSignal): Promise<NativeExecuteResult>
  readonly document: string | undefined
  close(): void
}

const MAX_DEADLINE_MS = 10 * 60_000
const text = (value: unknown, limit = 256): value is string => typeof value === "string" && value.length > 0 && value.length <= limit && !value.includes("\0")
const requestID = (value: unknown): value is string => typeof value === "string" && /^[A-Za-z0-9_-]{1,64}$/.test(value)
const code = (value: unknown): value is string => typeof value === "string" && /^[a-z][a-z0-9_]{0,63}$/.test(value)
const errorText = (value: unknown): value is string => typeof value === "string" && value.length <= 512
const u64 = (value: unknown): value is string => typeof value === "string" && /^(0|[1-9][0-9]{0,19})$/.test(value) && BigInt(value) <= 18446744073709551615n
const documentID = (value: unknown): value is string => text(value, 128) && !value.includes(":")
const format = (value: unknown): value is GridcraftFormat => value === "xlsx" || value === "xlsm"
const exact = (value: Record<string, unknown>, keys: string[]) => Object.keys(value).length === keys.length && keys.every(key => key in value)
const failure = (value: Record<string, unknown>) => exact(value, ["type", "requestId", "code", "error"]) && code(value.code) && errorText(value.error)
// The cells the person kept: display text of each side, at most 256 characters (longer ones end in "…").
const cellText = (value: unknown): value is string => typeof value === "string" && value.length <= 257
function executeConflicts(value: unknown, addressesOnly: boolean): NativeExecuteConflict[] | undefined {
  if (!Array.isArray(value) || value.length > NATIVE_EXECUTE_MAX_CONFLICTS) return undefined
  const out: NativeExecuteConflict[] = []
  for (const c of value) {
    if (!c || typeof c !== "object" || !exact(c as Record<string, unknown>, addressesOnly ? ["sheet", "cell"] : ["sheet", "cell", "agent", "kept"])) return undefined
    const { sheet, cell, agent, kept } = c as Record<string, unknown>
    if (!text(sheet, 255) || typeof cell !== "string" || !/^\$?[A-Z]{1,3}\$?[1-9][0-9]{0,6}$/.test(cell)  ) return undefined
    if (addressesOnly) out.push({ sheet, cell })
    else {
      if (!cellText(agent) || !cellText(kept)) return undefined
      out.push({ sheet, cell, agent, kept })
    }
  }
  return out
}
const MAX_REFUSED_PARTS = 32
const writerFidelityDetails = new Set([
  "formula_cache_type/worksheet/formula_cache/cache_kind_compatible",
  "package_edit/content_types/override/workbook_format",
  "package_edit/workbook/workbook/non_cell_change",
  "package_edit/worksheet/worksheet/non_cell_change",
  "package_edit/worksheet/cell/style_changed",
  "package_edit/worksheet/cell/python_cell",
  "package_edit/worksheet/cell/unsupported_attribute",
  "package_edit/worksheet/cell/invalid_cell_type",
  "package_edit/worksheet/cell/invalid_style",
  "package_edit/worksheet/cell/unexpected_content",
  "package_edit/worksheet/cell/unsupported_child",
  "package_edit/worksheet/cell/nested_content",
  "package_edit/worksheet/formula/unsupported_attributes",
  "package_edit/worksheet/formula/unsupported_formula_kind",
  "package_edit/worksheet/formula/model_xml_mismatch",
  "package_edit/worksheet/value/unsupported_attributes",
  "package_edit/worksheet/value/unsupported_value_kind",
  "package_edit/worksheet/inline_string/unsupported_attributes",
  "package_edit/worksheet/inline_string/unsupported_structure",
  "package_edit/worksheet/formula/invalid_shared_group",
  "package_edit/worksheet/formula/shared_formula_changed",
])
function refusalPart(value: unknown): GridcraftFidelityPart | null {
  if (!record(value) || !code(value.code) || typeof value.count !== "number" || !Number.isSafeInteger(value.count) || value.count < 1) return null
  const basic = { code: value.code, count: value.count }
  if (exact(value, ["code", "count"])) return basic
  if (!exact(value, ["code", "count", "part", "element", "check"])) return null
  const { part, element, check } = value
  if (!code(part) || !code(element) || !code(check) || (!writerFidelityDetails.has([value.code, part, element, check].join("/"))
    && !isSheetStructureField(value.code, part, element, check))) return basic
  return { ...basic, part, element, check }
}
/** An error reply to a save-request: any contract code, and for fidelity_loss the parts it would drop. */
function saveRefusal(value: Record<string, unknown>): { code: string; parts: GridcraftFidelityPart[]; bytes?: Uint8Array } | null {
  if (failure(value)) return { code: value.code as string, parts: [] }
  const parts = value.parts, withFile = "bytes" in value
  // The refusal may carry the file as it would be written, for a local draft only.
  const bytes = withFile ? fileBytes(value.bytes) : undefined
  if (withFile && !bytes) return null
  if (!exact(value, ["type", "requestId", "code", "error", "parts", ...(withFile ? ["bytes"] : [])]) || value.code !== "fidelity_loss" || !errorText(value.error) || !Array.isArray(parts) || parts.length < 1 || parts.length > MAX_REFUSED_PARTS) return null
  const details: GridcraftFidelityPart[] = []
  for (const value of parts) {
    const part = refusalPart(value)
    if (!part) return null
    details.push(part)
  }
  return { code: "fidelity_loss", parts: details, ...(bytes ? { bytes } : {}) }
}
const fileBytes = (value: unknown): Uint8Array | null => value instanceof ArrayBuffer && value.byteLength > 0 && value.byteLength <= GRIDCRAFT_MAX_FILE_BYTES ? new Uint8Array(value) : null
const deadline = (ms: number) => Number.isFinite(ms) && ms >= 1 && ms <= MAX_DEADLINE_MS

export interface SheetVersionAdopted { revision: string; savedRevision: string; dirty: boolean }

interface Pending { kind: "open" | "save" | "copy" | "access" | "execute" | "adopt" | "adopt-version"; captureId?: string; version?: string; readOnly?: boolean; agentWins?: boolean; resolve(value: unknown): void; reject(error: Error): void; finish(): void }

export function createGridcraftPort(options: GridcraftPortOptions): GridcraftPort {
  if (!options.frame || !/^[a-f0-9]{64}$/.test(options.bundle)) throw new Error("invalid_native_port")
  const timeoutMs = options.timeoutMs ?? 10_000
  if (!deadline(timeoutMs)) throw new Error("invalid_native_deadline")
  let writeAccessMs = timeoutMs
  const pending = new Map<string, Pending>()
  // Saves the editor started (save-request seen, file not yet), and files waiting for ack or failure.
  const tickets = new Map<string, string>(), unanswered = new Map<string, GridcraftSavedFile>()
  let port: NativeStructuredPort | undefined, closed = false, loads = 0, ready = false, opening = false, follows = false, typed = 0n
  // Copies nobody waits for any more; their answers may still come.
  const abandoned = new Set<string>()
  let capabilities: SheetRealtimeCapability[] = []
  let bound: string | undefined, confirmedReadOnly = true, lastAcked: bigint | undefined, calculated = false
  const observe = (callback: () => void) => { try { callback() } catch { /* an observer never decides persistence */ } }
  const savesInFlight = () => [...pending.values()].filter(request => request.kind === "save").length + tickets.size + unanswered.size
  function close(reason?: string) {
    if (closed) return
    closed = true
    if (port) { port.onmessage = null; port.close() }
    for (const request of [...pending.values()]) { request.finish(); request.reject(new Error(reason ?? "native_port_closed")) }
    tickets.clear(); unanswered.clear()
    if (reason) observe(() => options.onError(reason))
  }
  function post(value: Record<string, unknown>, transfer?: Transferable[]): boolean {
    if (closed || !port) return false
    try { port.postMessage(value, transfer); return true } catch { close("native_port_send"); return false }
  }
  function rpc(kind: Pending["kind"], message: Record<string, unknown>, signal: AbortSignal, ms: number, transfer?: Transferable[], readOnly?: boolean): Promise<unknown> {
    if (closed || !port || signal.aborted || pending.size >= 8) return Promise.reject(new Error("native_port_unavailable"))
    const id = randomUUIDv4()
    return new Promise((resolve, reject) => {
      const expire = () => {
        // A late import or access change cannot be undone: end the port rather than guess.
        if (kind === "open") { request.finish(); reject(new Error("native_request_timeout")); close("native_open_unconfirmed") }
        else if (kind === "access" || kind === "adopt" || kind === "adopt-version") close(`native_${kind}_unconfirmed`)
        else { if (kind === "copy") abandoned.add(id); request.finish(); reject(new Error("native_request_timeout")) }
      }
      const abort = () => { if (kind === "open" || kind === "access" || kind === "adopt" || kind === "adopt-version") close(`native_${kind}_unconfirmed`); else { if (kind === "copy") abandoned.add(id); request.finish(); reject(new Error("native_request_aborted")) } }
      const cancel = drawnTimeout(expire, ms, options.drawn)
      const adoption = kind === "adopt" ? { captureId: message.captureId as string, version: message.version as string } : {}
      const request: Pending = { kind, readOnly, agentWins: kind === "execute" && message.keep === "agent", ...adoption, resolve, reject, finish() { cancel(); signal.removeEventListener("abort", abort); pending.delete(id) } }
      pending.set(id, request); signal.addEventListener("abort", abort, { once: true })
      post({ ...message, requestId: id }, transfer)
    })
  }
  function answer(raw: Record<string, unknown>, kind: Pending["kind"]): Pending | null {
    if (!requestID(raw.requestId)) { close("native_port_protocol"); return null }
    const request = pending.get(raw.requestId)
    if (!request || request.kind !== kind) { close("native_port_protocol"); return null }
    if (failure(raw)) { request.finish(); request.reject(new Error(raw.code as string)); return null }
    return request
  }
  function receive(raw: unknown) {
    if (closed) return
    if (!record(raw) || typeof raw.type !== "string") { close("native_port_protocol"); return }
    switch (raw.type) {
      case "gridcraft:ready": {
        if (!exact(raw, ["type", "version", "accessProtocol", "readOnly", ...("build" in raw ? ["build"] : []), ...("capabilities" in raw ? ["capabilities"] : [])]) || !text(raw.version, 128) || raw.accessProtocol !== 1 || typeof raw.readOnly !== "boolean" || "build" in raw && !engineBuildToken(raw.build)) break
        if (ready || raw.readOnly !== true) { close("native_access_boot_writable"); return }
        const build = "build" in raw ? raw.build as string : undefined
        if ("capabilities" in raw) {
          const flags = raw.capabilities
          if (!Array.isArray(flags) || flags.length > SHEET_SUPPORTED_CAPABILITIES.length
            || new Set(flags).size !== flags.length || !flags.every(flag => SHEET_SUPPORTED_CAPABILITIES.includes(flag))) break
          capabilities = flags as SheetRealtimeCapability[]
        }
        ready = true
        follows = countsInput(build)
        if (follows) post({ type: "gridcraft:follow-input" })
        observe(() => "capabilities" in raw ? options.onReady?.(raw.version as string, build, capabilities)
          : build === undefined ? options.onReady?.(raw.version as string) : options.onReady?.(raw.version as string, build))
        return
      }
      case "gridcraft:merged-adopted": {
        const request = answer(raw, "adopt"); if (!request) return
        if (!exact(raw, ["type", "requestId", "captureId", "document", "revision", "savedRevision", "version", "dirty"])
          || !bound || raw.document !== bound || raw.captureId !== request.captureId || raw.version !== request.version
          || !u64(raw.revision) || !savedRevisionToken(raw.savedRevision) || typeof raw.dirty !== "boolean") break
        unanswered.delete(request.captureId!)
        lastAcked = BigInt(raw.revision)
        request.finish()
        request.resolve({ revision: `${bound}:${raw.revision}`, savedRevision: `${bound}:${raw.savedRevision}`, dirty: raw.dirty } satisfies SheetMergedAdopted)
        return
      }
      case "gridcraft:version-adopted": {
        const request = answer(raw, "adopt-version"); if (!request) return
        if (!exact(raw, ["type", "requestId", "document", "revision", "savedRevision", "dirty"])
          || !bound || raw.document !== bound || !u64(raw.revision) || !savedRevisionToken(raw.savedRevision) || typeof raw.dirty !== "boolean") break
        lastAcked = BigInt(raw.revision)
        request.finish()
        request.resolve({ revision: `${bound}:${raw.revision}`, savedRevision: `${bound}:${raw.savedRevision}`, dirty: raw.dirty } satisfies SheetVersionAdopted)
        return
      }
      case "gridcraft:opened": {
        const request = answer(raw, "open"); if (!request) return
        const warnings = raw.warnings
        if (!exact(raw, ["type", "requestId", "document", "revision", "format", "calculated", "warnings"]) || !documentID(raw.document) || !u64(raw.revision) || !format(raw.format) || typeof raw.calculated !== "boolean" || !Array.isArray(warnings) || warnings.length > 64
          || !warnings.every(w => record(w) && exact(w, ["code", "count"]) && code(w.code) && Number.isSafeInteger(w.count) && (w.count as number) > 0)) break
        bound = raw.document as string
        request.finish(); request.resolve({ document: bound, revision: raw.revision, format: raw.format, calculated: raw.calculated, warnings: warnings.map(w => ({ code: w.code, count: w.count })) } satisfies GridcraftOpened); return
      }
      case "gridcraft:changed": {
        const withCalculated = "calculated" in raw
        if (!exact(raw, ["type", "document", "revision", "dirty", ...(withCalculated ? ["calculated"] : [])]) || !documentID(raw.document) || !u64(raw.revision) || typeof raw.dirty !== "boolean") break
        if (withCalculated && (typeof raw.calculated !== "boolean" || (calculated && raw.calculated === false))) break // one way: false to true
        if (bound === undefined) return // the empty workbook the editor starts with
        if (raw.document !== bound) { close("native_document_changed"); return }
        if (raw.calculated === true) calculated = true
        observe(() => options.onChanged({ document: bound!, revision: raw.revision as string, dirty: raw.dirty as boolean, ...(withCalculated ? { calculated: raw.calculated as boolean } : {}) })); return
      }
      case "gridcraft:dirty": {
        if (!exact(raw, ["type", "dirty"]) || typeof raw.dirty !== "boolean") break
        if (bound !== undefined) observe(() => options.onDirty?.(raw.dirty as boolean)); return
      }
      case "gridcraft:closed": {
        if (!exact(raw, ["type"])) break
        if (bound !== undefined) close("native_document_changed"); return
      }
      case "gridcraft:failed": {
        if (!exact(raw, ["type", "code", "error"]) || !code(raw.code) || !errorText(raw.error)) break
        close("native_engine_failed"); return
      }
      case "gridcraft:access": {
        const request = answer(raw, "access"); if (!request) { if (!closed) close("native_access_unconfirmed"); return }
        if (!exact(raw, ["type", "requestId", "readOnly"]) || typeof raw.readOnly !== "boolean") break
        if (raw.readOnly !== request.readOnly) { close("native_access_mismatch"); return }
        confirmedReadOnly = raw.readOnly; request.finish(); request.resolve(raw.readOnly); return
      }
      case "gridcraft:executed": {
        const request = answer(raw, "execute"); if (!request) return
        const agentWins = request.agentWins === true
        const conflicts = "conflicts" in raw ? executeConflicts(raw.conflicts, agentWins) : undefined
        if (agentWins && (typeof raw.dirty !== "boolean" || !savedRevisionToken(raw.savedRevision) || !conflicts)) break
        if (!exact(raw, ["type", "requestId", "document", "revision", "applied", ...(agentWins ? ["dirty"] : []), ...("savedRevision" in raw ? ["savedRevision"] : []), ...("conflicts" in raw ? ["conflicts"] : []), ...("conflictsTruncated" in raw ? ["conflictsTruncated"] : [])]) || "savedRevision" in raw && !savedRevisionToken(raw.savedRevision) || "conflicts" in raw && !conflicts || "conflictsTruncated" in raw && (raw.conflictsTruncated !== true || !conflicts) || !documentID(raw.document) || !u64(raw.revision) || !Number.isSafeInteger(raw.applied) || (raw.applied as number) < 1 || (raw.applied as number) > NATIVE_EXECUTE_MAX_COMMANDS) break
        if (raw.document !== bound) { close("native_document_changed"); return }
        request.finish(); request.resolve({ documentId: bound, revision: `${bound}:${raw.revision}`, ...("savedRevision" in raw ? { savedRevision: `${bound}:${raw.savedRevision}` } : {}), applied: raw.applied as number, ...(agentWins ? { dirty: raw.dirty as boolean } : {}), ...(conflicts ? { conflicts, conflictsTruncated: raw.conflictsTruncated === true } : {}) } satisfies NativeExecuteResult); return
      }
      case "gridcraft:save-request": {
        if (!exact(raw, ["type", "requestId", "document", "revision"]) || !requestID(raw.requestId) || !documentID(raw.document) || !u64(raw.revision)) break
        if (bound === undefined) return
        if (raw.document !== bound) { close("native_document_changed"); return }
        if (tickets.has(raw.requestId) || unanswered.has(raw.requestId) || pending.has(raw.requestId)) break
        if (savesInFlight() >= GRIDCRAFT_MAX_UNANSWERED_SAVES) { close("native_save_backpressure"); return }
        tickets.set(raw.requestId, raw.revision); return
      }
      case "gridcraft:save": {
        if ("code" in raw) {
          const refusal = saveRefusal(raw); if (!refusal || !requestID(raw.requestId)) break
          const id = raw.requestId, asked = pending.get(id), ticket = tickets.get(id)
          if (asked?.kind === "save") { asked.finish(); asked.reject(new GridcraftSaveRefused(refusal.code, refusal.parts, refusal.bytes)); return }
          if (ticket === undefined) break
          tickets.delete(id)
          observe(() => options.onSaveRefused?.({ requestId: id, revision: ticket, code: refusal.code, parts: refusal.parts, ...(refusal.bytes ? { bytes: refusal.bytes } : {}) })); return
        }
        if (!exact(raw, ["type", "requestId", "document", "revision", "name", "format", "bytes", ...("touched" in raw ? ["touched"] : [])]) || !requestID(raw.requestId) || !documentID(raw.document) || !u64(raw.revision) || !text(raw.name) || !format(raw.format)) break
        const bytes = fileBytes(raw.bytes); if (!bytes) break
        const touched = "touched" in raw ? { touched: raw.touched === "unknown" ? "unknown" as const : sheetTouched(raw.touched) } : {}
        if (bound === undefined || raw.document !== bound) { close("native_document_changed"); return }
        const id = raw.requestId, asked = pending.get(id), ticket = tickets.get(id)
        if (asked?.kind === "save") {
          const file: GridcraftSavedFile = { requestId: id, document: bound, revision: raw.revision, name: raw.name, format: raw.format, bytes, source: "host", ...touched }
          unanswered.set(id, file); asked.finish(); asked.resolve(file); return
        }
        if (ticket === undefined || ticket !== raw.revision) break
        tickets.delete(id)
        const file: GridcraftSavedFile = { requestId: id, document: bound, revision: raw.revision, name: raw.name, format: raw.format, bytes, source: "editor", ...touched }
        unanswered.set(id, file); observe(() => options.onSave(file)); return
      }
      case "gridcraft:export": {
        if (!exact(raw, ["type", "name", "bytes"]) || !text(raw.name)) break
        const bytes = fileBytes(raw.bytes); if (!bytes) break
        observe(() => options.onExport?.({ name: raw.name as string, bytes })); return
      }
      case "gridcraft:input": {
        if (!follows || !exact(raw, ["type", "document", "typed", "settled"]) || !documentID(raw.document) || !u64(raw.typed) || !u64(raw.settled)) break
        const count = BigInt(raw.typed), settled = BigInt(raw.settled)
        if (count < typed || settled > count) break // input is only ever added
        if (bound === undefined) return
        if (raw.document !== bound) { close("native_document_changed"); return }
        typed = count
        observe(() => options.onInput?.(settled < count)); return
      }
      case "gridcraft:unwritten": {
        if (!follows || !exact(raw, ["type", "document", "text"]) || !documentID(raw.document) || typeof raw.text !== "string" || !raw.text || raw.text.length > 64 * 1024) break
        if (bound === undefined) return
        if (raw.document !== bound) { close("native_document_changed"); return }
        const lost = raw.text
        observe(() => options.onUnwritten?.(lost)); return
      }
      case "gridcraft:copy": {
        if (requestID(raw.requestId) && abandoned.delete(raw.requestId)) return
        const request = answer(raw, "copy"); if (!request) return
        const bytes = fileBytes(raw.bytes)
        if (!exact(raw, ["type", "requestId", "document", "revision", "name", "format", "bytes", "touched", "complete"]) || !documentID(raw.document) || !u64(raw.revision) || !text(raw.name) || !format(raw.format) || typeof raw.complete !== "boolean" || !bytes) break
        if (raw.document !== bound) { close("native_document_changed"); return }
        request.finish()
        request.resolve({ document: bound, revision: raw.revision, format: raw.format, bytes, touched: raw.touched === "unknown" ? "unknown" : sheetTouched(raw.touched), complete: raw.complete } satisfies GridcraftCopy)
        return
      }
      case "gridcraft:edit-attempt": {
        if (!exact(raw, ["type", "document", "kind"]) || !documentID(raw.document) || raw.kind !== "pointer" && raw.kind !== "key") break
        if (bound === undefined || raw.document !== bound || !confirmedReadOnly) return
        observe(() => options.onEditAttempt?.(raw.kind as NativeEditAttempt)); return
      }
      case "gridcraft:held-input-dropped": {
        if (!exact(raw, ["type", "document", "reason"]) || !documentID(raw.document) || !(NATIVE_HELD_INPUT_DROPPED as readonly unknown[]).includes(raw.reason)) break
        observe(() => options.onHeldInputDropped?.(raw.reason as NativeHeldInputDropped)); return
      }
    }
    close("native_port_protocol")
  }
  return {
    get writeAccessMs() { return writeAccessMs },
    get document() { return bound },
    loaded() { if (++loads > 1) close("native_editor_reloaded") },
    handleWindowMessage(event) {
      if (closed) return false
      const hello = verifyEditorHello(event, options.frame, { namespace: "gridcraft", bundle: options.bundle, waiting: !port, loads, protocol: GRIDCRAFT_PROTOCOL })
      if (hello === null) return false
      if (hello !== "accept") { close(`native_editor_${hello}`); return false }
      try {
        const channel = options.createChannel?.() ?? (() => { const native = new MessageChannel(); return { port1: native.port1 as unknown as NativeStructuredPort, port2: native.port2 } })()
        port = channel.port1
        transferEditorPort(options.frame, channel, "gridcraft", { bundle: options.bundle }, receive, GRIDCRAFT_PROTOCOL)
        return true
      } catch { close("native_port_connect"); return false }
    },
    async open(file, openOptions, signal, ms) {
      if (!deadline(ms)) throw new Error("invalid_native_deadline")
      if (bound !== undefined || opening) throw new Error("native_open_bound")
      if (closed || !port || signal.aborted) throw new Error("native_port_unavailable")
      if (!ready) throw new Error("native_access_not_ready")
      if (!text(file?.name) || !/\.(xlsx|xlsm)$/i.test(file.name)) throw new Error("open_unsupported")
      if (!(file.bytes instanceof Uint8Array) || file.bytes.byteLength < 1 || file.bytes.byteLength > GRIDCRAFT_MAX_FILE_BYTES) throw new Error("invalid_native_open")
      if (typeof openOptions?.calculate !== "boolean" || typeof openOptions.autoFit !== "boolean") throw new Error("invalid_native_open")
      const copy = file.bytes.slice()
      opening = true
      const started = Date.now()
      try {
        const opened = await rpc("open", { type: "gridcraft:open", name: file.name, bytes: copy.buffer, calculate: openOptions.calculate, autoFit: openOptions.autoFit }, signal, ms, [copy.buffer]) as GridcraftOpened
        writeAccessMs = nativeWriteAccessMs(Math.max(ms, timeoutMs), Date.now() - started)
        return opened
      }
      finally { opening = false }
    },
    async requestSave(signal, ms) {
      if (!deadline(ms)) throw new Error("invalid_native_deadline")
      if (bound === undefined) throw new Error("native_open_required")
      if (savesInFlight() >= GRIDCRAFT_MAX_UNANSWERED_SAVES) throw new Error("native_save_backpressure")
      return await rpc("save", { type: "gridcraft:save-request" }, signal, ms) as GridcraftSavedFile
    },
    get copies() { return follows && bound !== undefined && !closed },
    async requestCopy(signal, ms) {
      if (!deadline(ms)) throw new Error("invalid_native_deadline")
      if (!follows || bound === undefined) throw new Error("native_copy_unavailable")
      return await rpc("copy", { type: "gridcraft:copy-request" }, signal, ms) as GridcraftCopy
    },
    ack(requestId, version) {
      const file = unanswered.get(requestId)
      if (!file || !u64(version) || closed) return false
      // A newer revision is already the saved baseline: an older file is a conflict, never a baseline.
      if (lastAcked !== undefined && BigInt(file.revision) < lastAcked) return false
      if (!post({ type: "gridcraft:save-ack", requestId, document: file.document, revision: file.revision, version })) return false
      unanswered.delete(requestId); lastAcked = BigInt(file.revision); return true
    },
    saveFailed(requestId, failed) {
      if (!unanswered.has(requestId) || !(GRIDCRAFT_SAVE_FAILURES as readonly string[]).includes(failed)) return false
      if (!post({ type: "gridcraft:save-failed", requestId, code: failed, error: "" })) return false
      unanswered.delete(requestId); return true
    },
    async setReadOnly(readOnly, signal) {
      if (closed || !port || !ready || signal.aborted || typeof readOnly !== "boolean" || [...pending.values()].some(request => request.kind === "access")) throw new Error("native_access_unavailable")
      if (!readOnly && bound === undefined) throw new Error("native_open_required")
      return await rpc("access", { type: "gridcraft:set-access", readOnly }, signal, readOnly ? timeoutMs : writeAccessMs, undefined, readOnly) as boolean
    },
    async adoptMerged(save, captureId, signal, adoptTimeoutMs = timeoutMs) {
      const file = unanswered.get(captureId)
      if (!deadline(adoptTimeoutMs) || !capabilities.includes("merge-capture-v1") || !capabilities.includes(SHEET_HEAD_RANGES_CAPABILITY) || !file || file.document !== bound || confirmedReadOnly
        || `${file.document}:${file.revision}` !== save.receipt.editorRevision) throw new Error("native_merge_unavailable")
      const bytes = new Uint8Array(save.bytes).buffer
      return await rpc("adopt", {
        type: "gridcraft:adopt-merged", captureId, document: file.document, captureRevision: file.revision,
        version: save.receipt.version, contentHash: save.contentHash, bytes, agentRanges: save.agentRanges, headRanges: save.headRanges,
      }, signal, adoptTimeoutMs, [bytes]) as SheetMergedAdopted
    },
    async adoptVersion(version, bytes, signal, adoptTimeoutMs = timeoutMs) {
      if (!deadline(adoptTimeoutMs) || !capabilities.includes(SHEET_ADOPT_VERSION_CAPABILITY) || bound === undefined || confirmedReadOnly
        || !u64(version) || version === "0" || !(bytes instanceof Uint8Array) || bytes.byteLength < 1 || bytes.byteLength > GRIDCRAFT_MAX_FILE_BYTES) throw new Error("native_adopt_version_unavailable")
      const copy = new Uint8Array(bytes).buffer
      return await rpc("adopt-version", { type: "gridcraft:adopt-version", document: bound, version, bytes: copy }, signal, adoptTimeoutMs, [copy]) as SheetVersionAdopted
    },
    setPresence(actors, reducedMotion, truncated) {
      if (!bound || !capabilities.includes("presence-v1")) return
      const message = { type: "gridcraft:presence", document: bound, actors: actors.slice(0, 32), reducedMotion,
        ...((truncated || actors.length > 32) && capabilities.includes(SHEET_PRESENCE_TRUNCATED_CAPABILITY) ? { truncated: true } : {}) }
      post(message)
    },
    async execute(commands, executeOptions, signal) {
      if (bound === undefined) throw new Error("native_open_required")
      if (!Array.isArray(commands) || commands.length < 1 || commands.length > NATIVE_EXECUTE_MAX_COMMANDS) throw new Error("native_execute_invalid")
      for (const entry of commands) {
        if (!entry || typeof entry !== "object" || !(NATIVE_EXECUTE_COMMANDS as readonly string[]).includes(entry.command) || entry.params !== undefined && (typeof entry.params !== "object" || entry.params === null || Array.isArray(entry.params))) throw new Error("native_execute_invalid")
      }
      const json = JSON.stringify(commands.map(entry => ({ command: entry.command, params: entry.params ?? {} })))
      if (new TextEncoder().encode(json).length > NATIVE_EXECUTE_MAX_BYTES) throw new Error("native_execute_invalid")
      let base: string | undefined
      if (executeOptions?.baseRevision !== undefined) {
        const cut = executeOptions.baseRevision.lastIndexOf(":")
        base = cut >= 0 ? executeOptions.baseRevision.slice(cut + 1) : executeOptions.baseRevision
        if (!savedRevisionToken(base)) throw new Error("native_execute_invalid")
      }
      const keep = executeOptions?.keep, label = executeOptions?.label
      // keep:"human" is always based on a saved version the editor confirmed.
      // A saved version's own revision (saved-<n>) is a base only for keep; the editor takes nothing else.
      // asEdit: the person's own change, left unsaved for the next save; never a replay of another author's log.
      const asEdit = executeOptions?.asEdit === true
      if (keep === undefined && base !== undefined && !u64(base) || keep !== undefined && ((keep !== "human" && (keep !== "agent" || !capabilities.includes("agent-wins-v1"))) || !validExecuteLabel(label) || base === undefined) || keep === undefined && label !== undefined || asEdit && keep !== undefined) throw new Error("native_execute_invalid")
      return await rpc("execute", { type: "gridcraft:execute", commands: json, saved: !asEdit, ...(base !== undefined ? { baseRevision: base } : {}), ...(keep ? { keep, label } : {}) }, signal, timeoutMs) as NativeExecuteResult
    },
    close() { close() },
  }
}
