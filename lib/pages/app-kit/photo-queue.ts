/** Why one photo was not taken. The others go on, except with `off`: the App shows no photos in that collection, so all of them wait for the person. */
export type PhotoProblem = "type" | "heic" | "size" | "dimensions" | "damaged" | "animated" | "colors" | "slow" | "other" | "off"
/** Why nothing more is sent: to this entry, or with `room`, `denied` and `version` to the whole App. */
export type PhotosStopped = "full" | "gone" | "room" | "denied" | "version"
export type PhotoSent = "saved" | { refused: PhotoProblem } | { stopped: PhotosStopped } | { again: true; after?: number }

export interface PhotoUpload { id: number; name: string; state: "waiting" | "sending" | "saved" | "failed"; why?: PhotoProblem | "offline" }
export interface EntryUploads { photos: readonly PhotoUpload[]; stopped?: { why: PhotosStopped; count: number } }
interface Entry { collection: string; id: string }
interface Item extends PhotoUpload { file: File; body?: Blob }

export const NO_UPLOADS: EntryUploads = { photos: [] }
/** Seconds before each new try. After the last one the photos wait for the person, or for the connection. */
const PAUSES = [2, 5, 10, 20, 30]

/** An old phone takes a few seconds; after this it is not going to end. */
const SHRINK_MS = 30_000

/** Reads the answer to one photo. status 0: there was none. */
export function photoSent(status: number, code: string, after?: number): PhotoSent {
  if (status >= 200 && status < 300) return "saved"
  if (code === "entry_photos_full") return { stopped: "full" }
  if (code === "app_full" || status === 507) return { stopped: "room" }
  if (code === "artifact_data_refreshing" || code === "upload_incomplete" || status === 0 || status === 408 || status === 429) return { again: true, after }
  if (code === "entry_photos_not_shown") return { refused: "off" }
  if (status === 409) return { stopped: "version" }
  if (status === 401 || status === 403) return { stopped: "denied" }
  if (status === 404) return { stopped: "gone" }
  if (status >= 500) return { again: true, after }
  // A proxy in front of the server may have a lower limit of its own.
  if (status === 413) return { refused: "size" }
  const problems: Record<string, PhotoProblem> = { photo_type: "type", photo_heic: "heic", photo_size: "size", photo_dimensions: "dimensions", photo_damaged: "damaged", photo_animated: "animated", photo_colors: "colors", photo_slow: "slow" }
  return { refused: Object.hasOwn(problems, code) ? problems[code] : "other" }
}

/**
 * The photos a person is adding to the entries of an App. They go one after
 * another, so a lost connection costs one photo and not all, and a photo that
 * is refused does not stop the rest. It lives outside the cards: another tab
 * of the App does not end it, closing the App does.
 */
export class PhotoQueue {
  private readonly entries = new Map<string, { entry: Entry; items: Item[]; view: EntryUploads }>()
  private readonly listeners = new Set<() => void>()
  private running: AbortController | null = null
  private wake: (() => void) | null = null
  private last = 0
  private tries = 0
  /** Set by the source of the App on every draw. */
  port: { send: (entry: Entry, body: Blob, name: string, signal: AbortSignal) => Promise<PhotoSent>; saved: () => void } | null = null

  constructor(private readonly shrink: (file: File) => Promise<Blob>) {}

  subscribe = (listener: () => void) => { this.listeners.add(listener); return () => { this.listeners.delete(listener) } }
  read = (collection: string, id: string): EntryUploads => this.entries.get(JSON.stringify([collection, id]))?.view ?? NO_UPLOADS

  /** How many photos leaving the App would lose. A refused one waits for a decision and not to be sent, unless nothing is wrong with the photo itself. */
  unsent = (): number => {
    let count = 0
    for (const { items } of this.entries.values()) count += items.filter(item => item.state === "waiting" || item.state === "sending" || item.why === "offline" || item.why === "off").length
    return count
  }

  add(entry: Entry, files: readonly File[]) {
    if (!files.length) return
    const key = JSON.stringify([entry.collection, entry.id]), known = this.entries.get(key)
    // What ended before is not counted with the new ones; what failed still waits for a decision.
    const kept = known?.items.some(item => item.state === "waiting" || item.state === "sending") ? known.items : known?.items.filter(item => item.state === "failed") ?? []
    const items = [...kept, ...files.map((file): Item => ({ id: ++this.last, name: file.name, state: "waiting", file }))]
    this.entries.set(key, { entry, items, view: NO_UPLOADS })
    this.show(key)
    this.start()
  }

  retry(id: number) {
    // Photos the App did not show wait for the same thing, so they go together.
    const held = [...this.entries.values()].find(({ items }) => items.some(item => item.id === id && item.why === "off"))?.entry.collection
    this.change((item, entry) => item.state === "failed" && (item.id === id || (item.why === "off" && entry.collection === held)), { state: "waiting", why: undefined })
    this.start()
  }

  /** Forgets a photo that is not being sent. */
  drop(id: number) {
    for (const [key, held] of this.entries) {
      const items = held.items.filter(item => item.id !== id || item.state === "sending")
      if (items.length !== held.items.length) { held.items = items; this.show(key) }
    }
    this.watch()
  }

  /** Ends everything; the queue can be used again. */
  stop() {
    this.running?.abort()
    this.running = null
    this.wake?.()
    this.entries.clear()
    this.watch()
    this.tell()
  }

  private start() {
    if (this.running) return
    const control = this.running = new AbortController()
    this.tries = 0
    this.watch()
    void this.run(control)
  }

  private async run(control: AbortController) {
    const { signal } = control
    for (let next = this.next(); next; next = this.next()) {
      const { item, entry } = next
      this.change(one => one === item, { state: "sending" })
      // The same bytes on every try: that is how the server knows them.
      item.body ??= await this.smaller(item.file)
      if (signal.aborted) return
      const sent = await this.port!.send(entry, item.body, item.name, signal).catch((): PhotoSent => ({ again: true }))
      if (signal.aborted) return
      if (typeof sent === "object" && "again" in sent) {
        this.change(one => one === item, { state: "waiting" })
        if (this.tries >= PAUSES.length) { this.change(one => one.state === "waiting", { state: "failed", why: "offline" }); break }
        await this.pause(Math.max(PAUSES[this.tries++], Math.min(sent.after ?? 0, 60)))
        if (signal.aborted) return
        continue
      }
      this.tries = 0
      if (sent === "saved") { item.body = undefined; this.change(one => one === item, { state: "saved" }); this.port!.saved() }
      else if ("refused" in sent && sent.refused === "off") this.change((one, { collection }) => collection === entry.collection && (one === item || one.state === "waiting"), { state: "failed", why: "off" })
      else if ("refused" in sent) this.change(one => one === item, { state: "failed", why: sent.refused })
      else { this.halt(sent.stopped, entry); this.port!.saved() }
    }
    this.running = null
    this.watch()
  }

  /** Whatever happens to the smaller copy, even nothing at all, the photo itself can go. */
  private async smaller(file: File): Promise<Blob> {
    let timer: ReturnType<typeof setTimeout> | undefined
    try {
      return await Promise.race([this.shrink(file), new Promise<Blob>(done => { timer = setTimeout(() => done(file), SHRINK_MS) })])
    } catch { return file } finally { clearTimeout(timer) }
  }

  private next() {
    for (const { items, entry } of this.entries.values()) {
      const item = items.find(one => one.state === "waiting")
      if (item) return { item, entry }
    }
  }

  private halt(why: PhotosStopped, at: Entry) {
    for (const [key, held] of this.entries) {
      if ((why === "full" || why === "gone") && held.entry.id + held.entry.collection !== at.id + at.collection) continue
      const left = held.items.filter(item => item.state !== "waiting" && item.state !== "sending"), count = held.items.length - left.length
      if (!count) continue
      held.items = left
      this.show(key, { why, count })
    }
  }

  private pause(seconds: number) {
    return new Promise<void>(done => {
      const end = () => { clearTimeout(timer); this.wake = null; done() }
      const timer = setTimeout(end, seconds * 1000)
      this.wake = end
    })
  }

  private readonly online = () => {
    this.tries = 0
    this.wake?.()
    this.change(item => item.why === "offline", { state: "waiting", why: undefined })
    if (this.next()) this.start()
  }
  /** While something is still to be sent, now or once the connection is back. */
  private watch() {
    if (this.unsent()) window.addEventListener("online", this.online)
    else window.removeEventListener("online", this.online)
  }

  private change(which: (item: Item, entry: Entry) => boolean, to: Partial<PhotoUpload>) {
    for (const [key, held] of this.entries) {
      let changed = false
      for (const item of held.items) if (which(item, held.entry)) { Object.assign(item, to); changed = true }
      if (changed) this.show(key, held.view.stopped)
    }
  }

  private show(key: string, stopped?: EntryUploads["stopped"]) {
    const held = this.entries.get(key)!
    held.view = { photos: held.items.map(({ id, name, state, why }) => ({ id, name, state, why })), stopped }
    this.tell()
  }
  private tell() { for (const listener of this.listeners) listener() }
}
