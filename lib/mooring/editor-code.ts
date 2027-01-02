/**
 * Hands an embedded editor its WebAssembly from this page's HTTP cache.
 *
 * The editor runs in a credentialless frame, which gets no lasting cache of its
 * own: Chrome downloaded 13 to 23 MB again on every opening. The page keeps the
 * file (its URL names the bundle's digest, so it never changes) and streams it
 * into the frame. The server's script in the frame asks for it
 * (internal/editororigin/codecache.js); when this page cannot give it, the frame
 * downloads the file itself as before. A download that breaks off half way ends
 * the opening, as the frame's own would.
 */
const WASM = /^[\w-]+(?:\/[\w-]+)*\.wasm$/
/** The frame asks while its document is parsed; a frame that never does is forgotten. */
const ASK_MS = 60_000

/** The bundle directory of an editor this origin serves, or null. */
function bundleDirectory(src: string): string | null {
  const url = new URL(src, window.location.href)
  return url.origin === window.location.origin && /^\/_editor\/b\/[0-9a-f]{64}\/index\.html$/.test(url.pathname) ? new URL("./", url).pathname : null
}

/** Files downloaded ahead or being downloaded; Chrome gives an editor opened meanwhile the same download. */
const ahead = new Map<string, { done: Promise<void>; finished: boolean; stop: AbortController }>()

function fetchEditorCode(path: string, init?: RequestInit): Promise<Response> {
  // Without cookies: the server refuses an editor file to a request that has them.
  return fetch(path, { ...init, credentials: "omit", cache: "force-cache" })
}

/** How long an opening may wait for the editor's code: 23 MB at about 1 Mbit/s. */
export const EDITOR_CODE_ARRIVAL_MS = 180_000

/** The same bytes; `ended` hears once that they are through, broke off or are no longer wanted. */
function watched(body: ReadableStream<Uint8Array>, ended: () => void): ReadableStream<Uint8Array> {
  const reader = body.getReader()
  return new ReadableStream<Uint8Array>({
    async pull(controller) {
      try {
        const { done, value } = await reader.read()
        if (done) { ended(); controller.close() } else controller.enqueue(value)
      } catch (cause) { ended(); controller.error(cause) }
    },
    cancel(reason) { ended(); return reader.cancel(reason) },
  }, { highWaterMark: 0 })
}

/**
 * Call before the frame gets its `src`. `onArrival` hears `true` when the frame
 * waits for its code and `false` when that is over: a slow line is not an editor
 * that does not answer.
 */
export function serveEditorCode(frame: HTMLIFrameElement, src: string, onArrival?: (arriving: boolean) => void): void {
  const directory = bundleDirectory(src)
  if (!directory) return
  const forget = () => { clearTimeout(timer); window.removeEventListener("message", onAsk) }
  const timer = setTimeout(forget, ASK_MS)
  const onAsk = (event: MessageEvent) => {
    if (!frame.contentWindow || event.source !== frame.contentWindow || event.origin !== "null") return
    if (event.data?.type !== "crewship:editor-code" || event.data.protocol !== 1 || event.ports.length !== 1) return
    forget()
    const port = event.ports[0]
    port.onmessage = async ({ data }) => {
      let arriving = false
      const ended = () => { if (arriving) { arriving = false; onArrival?.(false) } }
      try {
        // The name comes from the frame; it reaches only .wasm files of its own bundle.
        if (typeof data !== "string" || !WASM.test(data)) throw new Error("not editor code")
        port.postMessage("coming")
        arriving = true
        onArrival?.(true)
        const response = await fetchEditorCode(directory + data)
        if (!response.ok || !response.body) throw new Error(`editor code: ${response.status}`)
        const body = onArrival ? watched(response.body, ended) : response.body
        port.postMessage(body, [body])
      } catch { ended(); port.postMessage(null) }
    }
  }
  window.addEventListener("message", onAsk)
}

/** The newest call of prepareEditorCode; an earlier one starts nothing more. */
let latest: object | undefined

/**
 * Downloads editors into this page's cache one after another, before anyone
 * opens a document. `paths` are the server's (documents/status, editor_code)
 * and are now the only ones wanted: a download of another editor ends, so that
 * it does not slow down the document being opened. Returns a stop for what has
 * not started; a download under way finishes.
 */
export function prepareEditorCode(paths: readonly string[]): () => void {
  const mine = latest = {}
  for (const [path, entry] of ahead) {
    if (entry.finished || paths.includes(path)) continue
    ahead.delete(path)
    entry.stop.abort()
  }
  void (async () => {
    for (const path of paths) {
      if (latest !== mine) return
      await (ahead.get(path) ?? download(path)).done
    }
  })()
  return () => { if (latest === mine) latest = undefined }
}

function download(path: string) {
  const stop = new AbortController()
  const entry = { finished: false, stop, done: Promise.resolve() }
  entry.done = fetchEditorCode(path, { priority: "low", signal: stop.signal }).then(async response => {
    if (!response.ok) throw new Error(`editor code: ${response.status}`)
    await response.arrayBuffer()
    entry.finished = true
  }).catch(() => { if (ahead.get(path) === entry) ahead.delete(path) })
  ahead.set(path, entry)
  return entry
}

/** A path the server names for an editor's WebAssembly on this origin. */
export const isEditorCodePath = (value: unknown): value is string =>
  typeof value === "string" && /^\/_editor\/b\/[0-9a-f]{64}\/[\w-]+(?:\/[\w-]+)*\.wasm$/.test(value)
