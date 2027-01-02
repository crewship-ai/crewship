/**
 * Phase timings of a native document save, for measuring only. Nothing here
 * changes a save: a trace is kept only while `localStorage['crewship-debug-save']`
 * is `'1'`, and the last finished save is then published on
 * `window.__crewshipLastSaveTrace` (readable from Playwright). Timings and
 * sizes only, never document content.
 */
export interface NativeSaveTrace {
  /** `single-editor` (lease, 10 s idle, 10 s request deadline) or `realtime` (chat Sheet, 60 s publication deadline). */
  path: "single-editor" | "realtime"
  /** Bytes of the exported document. */
  bytes?: number
  /** Export of the document from the editor iframe (engine snapshot). */
  exportMs?: number
  /** Write of the local recovery draft (IndexedDB journal). */
  localWriteMs?: number
  /** SHA-256 of the exported bytes. */
  sha256Ms?: number
  /** Request body: base64/JSON assembly and gzip. */
  encodeMs?: number
  /** Whether the body was gzip-compressed, and the bytes sent. */
  gzip?: boolean
  sentBytes?: number
  /** fetch() until the response headers arrived: upload, server work and download start. */
  requestMs?: number
  /** From the start of the request until its body was sent (only when upload progress is reported). */
  uploadMs?: number
  /** From handing the attempt to the transport until its result was settled (encode + request + receipt checks). */
  roundTripMs?: number
  /** From the start of the capture until the result was settled. */
  totalMs?: number
  outcome?: "saved" | "unchanged" | "refused" | "uncertain"
  reason?: string
}

declare global {
  interface Window { __crewshipLastSaveTrace?: NativeSaveTrace }
}

export function saveTraceEnabled(): boolean {
  try { return typeof window !== "undefined" && window.localStorage.getItem("crewship-debug-save") === "1" } catch { return false }
}

const now = () => (typeof performance !== "undefined" ? performance.now() : Date.now())

/** A running trace: `phase` times one step, `finish` publishes it. */
export class SaveTraceRun {
  readonly trace: NativeSaveTrace
  private readonly started = now()
  constructor(path: NativeSaveTrace["path"]) { this.trace = { path } }
  async phase<T>(key: "exportMs" | "localWriteMs" | "sha256Ms" | "encodeMs" | "requestMs" | "roundTripMs", step: () => Promise<T>): Promise<T> {
    const at = now()
    try { return await step() } finally { this.trace[key] = Math.round((now() - at) * 10) / 10 }
  }
  finish(outcome: NonNullable<NativeSaveTrace["outcome"]>, reason?: string) {
    this.trace.outcome = outcome
    if (reason) this.trace.reason = reason
    this.trace.totalMs = Math.round((now() - this.started) * 10) / 10
    if (!saveTraceEnabled()) return
    try {
      window.__crewshipLastSaveTrace = { ...this.trace }
    } catch { /* Measuring never affects a save. */ }
  }
}

/** The trace of a request in flight, so the transport can add its own phases. */
const inFlight = new WeakMap<object, SaveTraceRun>()
export function traceRequest(request: object, run: SaveTraceRun | undefined) { if (run) inFlight.set(request, run) }
export function requestTrace(request: object): SaveTraceRun | undefined { return inFlight.get(request) }
