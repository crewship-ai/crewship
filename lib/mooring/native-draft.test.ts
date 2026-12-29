import { GRIDCRAFT_MAX_FILE_BYTES } from "./gridcraft-draft-file"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { Buffer } from "node:buffer"
import type { DocumentDraft } from "../document-queue"
import { draftFileAdapter, openNativeDraftJournal, validNativeDraft, type NativeDraft } from "./native-draft"

const mock = vi.hoisted(() => ({ open: vi.fn(), purge: vi.fn(), removeRow: vi.fn(), retire: undefined as undefined | (() => Promise<void>) }))
vi.mock("../document-queue", async importOriginal => ({
  ...await importOriginal<typeof import("../document-queue")>(),
  openDocumentDrafts: mock.open,
  purgeDocumentDrafts: mock.purge,
  removeDocumentDraftRow: mock.removeRow,
  registerDocumentDraftWriter: (_human: string, retire: () => Promise<void>) => { mock.retire = retire; return () => {} },
}))
vi.mock("../protected-document-drafts", () => ({ openProtectedDocumentDrafts: mock.open }))
const scope = { human: "h", workspace: "w", page: "p", applicationId: "wordcraft" }
const draft = (): NativeDraft => ({ applicationId: "wordcraft", enginePin: "engine-1", sessionId: "tab-a", generation: "1", baseVersion: "1", editorRevision: "doc:1:0", bytes: new Uint8Array([1, 2, 255]) })
const rows = new Map<string, DocumentDraft>()
function storage(exclusive = true) {
  return { exclusive, load: vi.fn(async () => [...rows.values()]), put: vi.fn(async (row: DocumentDraft) => { rows.set(row.id, row) }), remove: vi.fn(async (id: string) => { rows.delete(id) }), close: vi.fn() }
}
beforeEach(() => { rows.clear(); mock.open.mockReset(); mock.purge.mockReset(); mock.purge.mockImplementation(async () => { rows.clear() }); mock.removeRow.mockReset(); mock.removeRow.mockImplementation(async (_h: string, _w: string, _p: string, row: { id: string }) => { rows.delete(row.id) }); mock.retire = undefined })
afterEach(() => vi.restoreAllMocks())

it("bounds raw native bytes at the server's 32 MiB limit separately from the encoded journal budget", () => {
  expect(validNativeDraft({ ...draft(), bytes: new Uint8Array(32 * 1024 * 1024 + 1) })).toBe(false)
})

it("reuses the existing journal with bounded native opt-in and offers reload drafts only for compare/copy", async () => {
  mock.open.mockResolvedValue(storage())
  const first = await openNativeDraftJournal(scope)
  const original = draft(); original.bytes = new Uint8Array(5 * 1024 * 1024).fill(73)
  original.bytes[0] = 0; original.bytes[1] = 255; original.bytes[original.bytes.length - 1] = 41
  await first.persist(original)
  await first.close()
  const reloaded = await openNativeDraftJournal(scope)
  const recovered = await reloaded.recovery()
  // The encoded budget still admits the old base64 rows.
  expect(mock.open).toHaveBeenCalledWith("h", "w", "p", { maxDraftBytes: 96 * 1024 * 1024, requireExclusive: true })
  expect(recovered).toHaveLength(1)
  expect(recovered[0].actions).toEqual(["compare", "copy"])
  expect(Buffer.from(recovered[0].draft.bytes).equals(Buffer.from(original.bytes))).toBe(true)
  expect(recovered[0].draft).toMatchObject({ generation: "1", sessionId: "tab-a", baseVersion: "1", enginePin: "engine-1" })
  await reloaded.close()
})

it("refuses a native writer when the underlying journal did not acquire an exclusive lock", async () => {
  const store = storage(false); mock.open.mockResolvedValue(store)
  await expect(openNativeDraftJournal(scope)).rejects.toThrow()
  expect(store.put).not.toHaveBeenCalled(); expect(store.close).toHaveBeenCalledOnce()
})

it("an old ACK never removes a newer durable native snapshot", async () => {
  mock.open.mockResolvedValue(storage())
  const journal = await openNativeDraftJournal(scope)
  await journal.persist(draft())
  await journal.persist({ ...draft(), bytes: new Uint8Array([4]), editorRevision: "doc:2:0" })
  await journal.confirm(draft())
  expect(rows.size).toBe(1)
  await journal.close()
})

it("waits for an already-started IDB write before privacy purge and refuses late writes", async () => {
  const store = storage()
  let finish!: () => void
  store.put.mockImplementationOnce(row => new Promise<void>(resolve => { finish = () => { rows.set(row.id, row); resolve() } }))
  mock.open.mockResolvedValue(store)
  const journal = await openNativeDraftJournal(scope)
  const writing = journal.persist(draft())
  const observed = writing.catch(() => {})
  await vi.waitFor(() => expect(store.put).toHaveBeenCalledOnce())
  const retired = journal.revokeRead()
  expect(mock.purge).not.toHaveBeenCalled()
  finish()
  await retired; await observed
  expect(rows.size).toBe(0)
  await expect(journal.persist(draft())).rejects.toThrow()
})

it("retires synchronously during sign-out even if IndexedDB opens late", async () => {
  let finish!: (value: ReturnType<typeof storage>) => void
  mock.open.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const opening = openNativeDraftJournal(scope)
  const rejected = expect(opening).rejects.toThrow()
  const retirement = mock.retire!()
  const store = storage(); finish(store)
  await retirement; await rejected
  expect(store.close).toHaveBeenCalled()
  expect(store.put).not.toHaveBeenCalled()
})

it("captures immutable human and Page scope before the IndexedDB open awaits", async () => {
  let finish!: (value: ReturnType<typeof storage>) => void
  mock.open.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const mutableScope = { ...scope }
  const opening = openNativeDraftJournal(mutableScope)
  Object.assign(mutableScope, { human: "other", workspace: "other", page: "other", applicationId: "gridcraft" })
  finish(storage()); const journal = await opening
  await journal.persist(draft()); await journal.revokeRead()
  expect(mock.purge).toHaveBeenCalledExactlyOnceWith("h", "w", "p")
})

it("keeps the exclusive store until a requested read purge completes and lets close join it", async () => {
  let finish!: () => void
  mock.purge.mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve }))
  const store = storage(); mock.open.mockResolvedValue(store)
  const journal = await openNativeDraftJournal(scope)
  const purging = journal.revokeRead()
  await vi.waitFor(() => expect(mock.purge).toHaveBeenCalledOnce())
  let closed = false
  const closing = journal.close().then(() => { closed = true })
  await Promise.resolve()
  expect(closed).toBe(false); expect(store.close).not.toHaveBeenCalled()
  finish(); await Promise.all([purging, closing])
  expect(store.close).toHaveBeenCalledOnce()
})

it("G4 B20: confirm retires only this mount's row; discardRecovered removes the recovered row of an earlier mount", async () => {
  mock.open.mockResolvedValue(storage())
  const first = await openNativeDraftJournal(scope)
  await first.persist(draft())
  await first.close()
  const second = await openNativeDraftJournal(scope)
  const [recovered] = await second.recovery()
  await second.confirm(recovered.draft)
  expect(rows.size).toBe(1) // confirm cannot reach another mount's row
  await second.discardRecovered(recovered)
  expect(rows.size).toBe(0)
  await second.close()
})

it("G4 B20: discardRecovered keeps a recovered row that changed since it was read", async () => {
  mock.open.mockResolvedValue(storage())
  const first = await openNativeDraftJournal(scope)
  await first.persist(draft())
  await first.close()
  const second = await openNativeDraftJournal(scope)
  const [recovered] = await second.recovery()
  const [row] = [...rows.values()]; rows.set(row.id, { ...row, snapshot: row.snapshot.replace("doc:1:0", "doc:9:0") })
  await second.discardRecovered(recovered)
  expect(rows.size).toBe(1)
  await second.close()
})

it("a closed journal refuses a scope purge but erases exactly its own row (#4348)", async () => {
  mock.open.mockImplementation(async () => storage())
  const old = await openNativeDraftJournal(scope)
  await old.persist(draft())
  const [oldId] = [...rows.keys()]
  await old.close()
  const fresh = await openNativeDraftJournal(scope)
  await fresh.persist({ ...draft(), sessionId: "tab-b" })
  await expect(old.revokeRead()).rejects.toThrow()
  expect(mock.purge).not.toHaveBeenCalled()
  await old.eraseOwnRow!()
  expect(mock.removeRow).toHaveBeenCalledOnce()
  expect(mock.removeRow).toHaveBeenCalledWith("h", "w", "p", { schema: 1, epoch: "native-v1", id: oldId })
  expect(rows.has(oldId)).toBe(false)
  expect(rows.size).toBe(1)
  await expect(old.persist(draft())).rejects.toThrow()
  await fresh.close()
})

it("G4 B20: confirm retires only this mount's row; discardRecovered removes the recovered row of an earlier mount", async () => {
  mock.open.mockResolvedValue(storage())
  const first = await openNativeDraftJournal(scope)
  await first.persist(draft())
  await first.close()
  const second = await openNativeDraftJournal(scope)
  const [recovered] = await second.recovery()
  await second.confirm(recovered.draft)
  expect(rows.size).toBe(1) // confirm cannot reach another mount's row
  await second.discardRecovered(recovered)
  expect(rows.size).toBe(0)
  await second.close()
})

it("G4 B20: discardRecovered keeps a recovered row that changed since it was read", async () => {
  mock.open.mockResolvedValue(storage())
  const first = await openNativeDraftJournal(scope)
  await first.persist(draft())
  await first.close()
  const second = await openNativeDraftJournal(scope)
  const [recovered] = await second.recovery()
  const [row] = [...rows.values()]; rows.set(row.id, { ...row, snapshot: row.snapshot.replace("doc:1:0", "doc:9:0") })
  await second.discardRecovered(recovered)
  expect(rows.size).toBe(1)
  await second.close()
})

it("keeps the file of a refused save as a lossy draft that is only offered for download, with the parts it drops", async () => {
  const pk = new Uint8Array([0x50, 0x4b, 7])
  const lossy: NativeDraft = { ...draft(), applicationId: "gridcraft", format: "xlsx", bytes: pk, lossy: [{ code: "pivot_formats", count: 583 }] }
  expect(validNativeDraft(lossy)).toBe(true)
  // Only a workbook file is lossy, with 1 to 32 well-formed parts.
  expect(validNativeDraft({ ...lossy, format: undefined })).toBe(false)
  expect(validNativeDraft({ ...lossy, lossy: [] })).toBe(false)
  expect(validNativeDraft({ ...lossy, lossy: [{ code: "Pivot!", count: 1 }] })).toBe(false)
  expect(validNativeDraft({ ...lossy, lossy: [{ code: "charts", count: 0 }] })).toBe(false)
  expect(validNativeDraft({ ...lossy, bytes: new Uint8Array(0) })).toBe(false)
  mock.open.mockResolvedValue(storage())
  const journal = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  await journal.persist(lossy)
  await journal.close()
  mock.open.mockResolvedValue(storage())
  const reopened = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  const [recovered] = await reopened.recovery()
  expect(recovered.actions).toEqual(["download"])
  expect(recovered.draft.lossy).toEqual([{ code: "pivot_formats", count: 583 }])
  expect(Array.from(recovered.draft.bytes)).toEqual([0x50, 0x4b, 7])
  await reopened.close()
})
it("keeps a workbook file draft up to the workbook limit, only when it is a zip, and carries its format through the journal", async () => {
  const pk = (n: number) => { const b = new Uint8Array(n); b[0] = 0x50; b[1] = 0x4b; return b }
  const wb = (bytes: Uint8Array, format: "xlsx" | "xlsm" = "xlsm"): NativeDraft => ({ ...draft(), applicationId: "gridcraft", format, bytes })
  expect(validNativeDraft(wb(pk(40 * 1024 * 1024)))).toBe(true)
  expect(validNativeDraft(wb(pk(GRIDCRAFT_MAX_FILE_BYTES + 1)))).toBe(false)
  expect(validNativeDraft(wb(new Uint8Array([0x7b, 0x7d])))).toBe(false)
  expect(validNativeDraft({ ...wb(pk(4)), format: "xls" as never })).toBe(false)
  // The file format, its limit and signature belong to the application's adapter; a format no adapter
  // of that application names is not a draft.
  expect(validNativeDraft({ ...wb(pk(4)), applicationId: "wordcraft" })).toBe(false)
  expect(draftFileAdapter("gridcraft")?.formats).toEqual(["xlsx", "xlsm"])
  expect(draftFileAdapter("wordcraft")).toBeUndefined()
  // A native draft keeps its own 32 MiB bound.
  expect(validNativeDraft({ ...draft(), bytes: pk(40 * 1024 * 1024) })).toBe(false)
  mock.open.mockResolvedValue(storage())
  const journal = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  await journal.persist(wb(pk(8), "xlsm"))
  await journal.close()
  mock.open.mockResolvedValue(storage())
  const reopened = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  const [recovered] = await reopened.recovery()
  expect(recovered?.draft.format).toBe("xlsm")
  expect(Array.from(recovered?.draft.bytes ?? [])).toEqual(Array.from(pk(8)))
  await reopened.close()
})

it("keeps a protected conflict archive across saves and reload, and retires it on read loss", async () => {
  const sheet = { ...scope, applicationId: "gridcraft" }
  const store = storage()
  mock.open.mockResolvedValue(store)
  const original: NativeDraft = { ...draft(), applicationId: "gridcraft", format: "xlsx", bytes: Uint8Array.of(80, 75, 3, 4, 91) }
  const first = await openNativeDraftJournal(sheet)
  await first.persist(original)
  const overlap = [{ sheet: "Data", a1: "B2" }]
  await first.archiveConflict!(original, overlap)
  await first.confirm(original)
  const later = { ...original, editorRevision: "doc:2", bytes: Uint8Array.of(80, 75, 3, 4, 94) }
  await first.persist(later)
  await first.confirm(later)
  await first.close()
  const opened = await openNativeDraftJournal(sheet)
  const recovered = await opened.recovery()
  expect(recovered).toHaveLength(1)
  expect(recovered[0]).toMatchObject({ draft: original, overlap, actions: ["compare", "copy"] })
  await opened.revokeRead()
  expect(rows.size).toBe(0)
})

// D11: a Sheet draft keeps the cells it changed (and the version they count from), so a new editor opened on it
// saves exactly those changes; which cells a save named never stops its row from being retired.
it("keeps a workbook draft's touched cells through the journal, and retires the row whatever a save named", async () => {
  const pk = new Uint8Array([0x50, 0x4b, 3, 4])
  const wb = (extra: Partial<NativeDraft> = {}): NativeDraft => ({ ...draft(), applicationId: "gridcraft", format: "xlsx", baseVersion: "3", bytes: pk, ...extra })
  expect(validNativeDraft(wb({ touched: ["'L'!B2"], touchedBase: "2" }))).toBe(true)
  expect(validNativeDraft(wb({ touched: "unknown" }))).toBe(true)
  expect(validNativeDraft(wb({ touched: ["'L'!B2"], touchedBase: "3" })), "a touched base is older than the base").toBe(false)
  expect(validNativeDraft(wb({ touchedBase: "2" })), "a base without cells").toBe(false)
  expect(validNativeDraft({ ...draft(), touched: ["'L'!B2"] }), "a native document names no cells").toBe(false)
  expect(validNativeDraft(wb({ touched: Array.from({ length: 2001 }, (_, i) => `'L'!A${i + 1}`) }))).toBe(false)
  mock.open.mockResolvedValue(storage())
  const journal = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  await journal.persist(wb({ touched: ["'L'!B2", "'L'!C3"], touchedBase: "2" }))
  await journal.close()
  mock.open.mockResolvedValue(storage())
  const reopened = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  const [recovered] = await reopened.recovery()
  expect(recovered?.draft).toMatchObject({ baseVersion: "3", touched: ["'L'!B2", "'L'!C3"], touchedBase: "2" })
  // This mount's own row: Keep mine sends "unknown" for the same capture, and still retires it.
  await reopened.persist(wb({ editorRevision: "doc:9", touched: ["'L'!D4"] }))
  expect(rows.size).toBe(2)
  await reopened.confirm(wb({ editorRevision: "doc:9", touched: "unknown" }))
  expect(rows.size).toBe(1)
  await reopened.close()
  // A stored list that is no longer valid costs the cells, never the draft.
  const [only] = [...rows.values()]
  rows.set(only.id, { ...only, snapshot: only.snapshot.replace('"touchedBase":"2"', '"touchedBase":"9"') })
  mock.open.mockResolvedValue(storage())
  const again = await openNativeDraftJournal({ ...scope, applicationId: "gridcraft" })
  const [lenient] = await again.recovery()
  expect(lenient?.draft.touched).toBe("unknown")
  expect(lenient?.draft.touchedBase).toBeUndefined()
  await again.close()
})

it("reads a v0.1.0-rc.5 Word draft and keeps its inline bytes readable after rollback", async () => {
  mock.open.mockResolvedValue(storage())
  const snapshot = {
    kind: "native-whole-document-v1", applicationId: "wordcraft", enginePin: "engine-1",
    sessionId: "tab-a", generation: "1", baseVersion: "1", editorRevision: "doc:1:0", nativeBase64: "AQL/",
  }
  rows.set("old", { id: "old", schema: 1, epoch: "native-v1", attempted: true, update: "", snapshot: JSON.stringify(snapshot) })
  const journal = await openNativeDraftJournal(scope)
  const [recovered] = await journal.recovery()
  expect(recovered.draft).toEqual(draft())
  await journal.persist(recovered.draft)
  await journal.close()
  const written = [...rows.values()].find(row => row.id !== "old")!
  expect(written).toMatchObject({ schema: 1, epoch: "native-v1" })
  expect(JSON.parse(written.snapshot)).toMatchObject(snapshot)
})

it("reads legacy workbook rows and preserves the previous row after a failed replacement", async () => {
  const sheet = { ...scope, applicationId: "gridcraft" }
  const store = storage()
  mock.open.mockResolvedValue(store)
  const { bytes: _ignored, ...metadata } = draft()
  const file = { ...metadata, applicationId: "gridcraft", format: "xlsx" as const }
  rows.set("old", { id: "old", schema: 1, epoch: "native-v1", attempted: true, update: "", snapshot: JSON.stringify({ ...file, kind: "native-whole-document-v1", nativeBase64: "UEsDBA==" }) })
  const journal = await openNativeDraftJournal(sheet)
  expect((await journal.recovery())[0].draft.bytes).toEqual(Uint8Array.of(80, 75, 3, 4))
  await journal.persist({ ...file, bytes: Uint8Array.of(80, 75, 1) })
  store.put.mockRejectedValueOnce(new DOMException("full", "QuotaExceededError"))
  const next = { ...file, bytes: Uint8Array.of(80, 75, 2) }
  await expect(journal.persist(next)).rejects.toThrow("full")
  await journal.confirm(next)
  await journal.close()
  const reopened = await openNativeDraftJournal(sheet)
  expect((await reopened.recovery())[1].draft.bytes).toEqual(Uint8Array.of(80, 75, 1))
  await reopened.close()
})

it("an incomplete Sheet copy says so when it is found again, and a complete one never does", async () => {
  mock.open.mockResolvedValue(storage())
  const sheet = { ...scope, applicationId: "gridcraft" }, bytes = new Uint8Array([0x50, 0x4b, 3, 4, 1])
  const first = await openNativeDraftJournal(sheet)
  const copy: NativeDraft = { ...draft(), applicationId: "gridcraft", format: "xlsx", bytes, incomplete: true }
  await first.persist(copy)
  expect(JSON.parse([...rows.values()][0].snapshot).incomplete).toBe(true)
  // The confirmation of a whole save is not one of this copy.
  await first.confirm({ ...copy, incomplete: undefined })
  expect(rows.size).toBe(1)
  const { incomplete: _mark, ...whole } = copy
  await first.persist(whole)
  expect(JSON.parse([...rows.values()][0].snapshot)).not.toHaveProperty("incomplete")
  await first.close()
  expect(validNativeDraft({ ...draft(), incomplete: true }), "a Word copy too").toBe(true)
})
