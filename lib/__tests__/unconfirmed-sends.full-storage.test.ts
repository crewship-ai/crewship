import { beforeEach, expect, it, vi } from "vitest"
import { createUnconfirmedSends, type UnconfirmedSend } from "@/lib/unconfirmed-sends"

const disk = new Map<string, string>()
/** What the browser refuses to write, null when it writes everything. */
let refuses: ((key: string, value: string) => boolean) | null = null
const said: unknown[] = []
class Tabs {
  static open = new Set<Tabs>()
  onmessage: ((event: { data: unknown }) => void) | null = null
  constructor() { Tabs.open.add(this) }
  postMessage(data: unknown) { said.push(data); for (const tab of [...Tabs.open]) if (tab !== this) tab.onmessage?.({ data }) }
  close() { Tabs.open.delete(this) }
}

beforeEach(() => {
  disk.clear(); Tabs.open.clear(); said.length = 0; refuses = null
  vi.stubGlobal("BroadcastChannel", Tabs)
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { if (refuses?.(k, String(v))) throw new DOMException("full", "QuotaExceededError"); disk.set(k, String(v)) })
  vi.mocked(localStorage.removeItem).mockImplementation((k) => { disk.delete(k) })
  Object.defineProperty(localStorage, "length", { configurable: true, get: () => disk.size })
  Object.defineProperty(localStorage, "key", { configurable: true, value: (i: number) => [...disk.keys()][i] ?? null })
})

const TEXT = "Pay invoice 42"
const message = (): UnconfirmedSend => ({ userId: "u", sessionId: "c", clientMessageId: "id-1", content: TEXT, frame: { type: "send_message", payload: JSON.stringify({ content: TEXT, client_message_id: "id-1" }) }, queued: true, at: Date.now() })
const tab = () => { const sends = createUnconfirmedSends(); sends.listen(() => {}); return sends }
const record = () => JSON.parse([...disk.values()][0]) as UnconfirmedSend
/** A full storage: a value may be replaced only by one that is not longer. */
const full = (key: string, value: string) => value.length > (disk.get(key)?.length ?? 0)

/** A wrote it for later, B sends it and hears the answer, then A connects again. */
function settledElsewhere(refusal: typeof refuses) {
  const a = tab(), b = tab()
  a.keepForLater(message())
  refuses = refusal
  b.begin("u", "c")
  const send = b.next("u", "c")!
  b.handOver(send, true)
  const handed = record()
  b.settle("u", "c", ["id-1"])
  a.connectionEnded()
  a.begin("u", "c")
  return { a, b, handed }
}

it.each([["every write fails", () => true], ["the storage is full", full]])("a message settled in another tab is not sent again when %s", (_how, refusal) => {
  const { a, b } = settledElsewhere(refusal)
  expect(a.next("u", "c")).toBeUndefined()
  expect(b.list("u", "c")).toEqual([])
  expect(JSON.stringify(said)).not.toContain("invoice")
})

it("the trace replaces the record in a full storage, and the record was marked as handed over before", () => {
  const { handed } = settledElsewhere(full)
  expect(handed.unsent).toBeUndefined()
  expect(record()).toMatchObject({ clientMessageId: "id-1", returned: true, content: "" })
})

it("the record stays, marked as handed over, when only its trace cannot be written", () => {
  settledElsewhere((_key, value) => value.includes('"returned":true'))
  expect(record()).toMatchObject({ content: TEXT, clientMessageId: "id-1" })
  expect(record().unsent).toBeUndefined()
})

it("the record is never removed before its trace is written", () => {
  settledElsewhere(null)
  expect(localStorage.removeItem).not.toHaveBeenCalled()
})

it("the page that wrote it learns that another one sent it, also when that could not be stored", () => {
  const a = tab(), b = tab()
  a.keepForLater(message())
  refuses = () => true
  b.begin("u", "c")
  b.handOver(b.next("u", "c")!, true)
  expect(a.list("u", "c")[0]).toMatchObject({ dedupeAtSend: true })
  expect(a.list("u", "c")[0].unsent).toBeUndefined()
})

it("Stop is stored in a full storage too", () => {
  const a = tab(), send = message()
  a.keep(send)
  refuses = full
  a.markStopped(send)
  expect(record()).toMatchObject({ stopped: true, content: TEXT })
})
