import { afterEach, expect, it, vi } from "vitest"
import { DocumentStorageError, DocumentStorageFull, openDocumentDrafts } from "./document-queue"

afterEach(() => vi.unstubAllGlobals())

function storage() {
  vi.stubGlobal("navigator", {})
  const put = vi.fn(() => ({}))
  const db = { close: vi.fn(), transaction: () => {
    const tx = { objectStore: () => ({ put }), oncomplete: null as null | (() => void), abort: vi.fn() }
    queueMicrotask(() => tx.oncomplete?.())
    return tx
  } }
  vi.stubGlobal("indexedDB", { open: () => {
    const request = { result: db, onsuccess: null as null | (() => void) }
    queueMicrotask(() => request.onsuccess?.())
    return request
  } })
  return put
}

it("keeps the legacy 4 MiB journal cap and opts a native document into a bounded larger row", async () => {
  const put = storage()
  const draft = { id: "large-native", schema: 1, epoch: "native", attempted: false, update: "", snapshot: "x".repeat(5 * 1024 * 1024) }
  const legacy = await openDocumentDrafts("h", "w", "p")
  await expect(legacy.put(draft)).rejects.toBeInstanceOf(DocumentStorageError)
  expect(put).not.toHaveBeenCalled()
  legacy.close()
  const native = await openDocumentDrafts("h", "w", "p", { maxDraftBytes: 64 * 1024 * 1024 })
  await native.put(draft)
  expect(put).toHaveBeenCalledOnce()
  native.close()
})

it("a chosen cap counts bytes, not characters", async () => {
  const put = storage()
  const store = await openDocumentDrafts("h", "w", "p", { maxDraftBytes: 1024 })
  await expect(store.put({ id: "wide", schema: 1, epoch: "native", attempted: false, update: "", snapshot: "\u{1F600}".repeat(300) })).rejects.toBeInstanceOf(DocumentStorageError)
  expect(put).not.toHaveBeenCalled()
  store.close()
})

it("rejects a cap above 128 MiB before opening private storage, and opens at 128 MiB (a sealed 64 MiB workbook row)", async () => {
  storage()
  const open = vi.spyOn(indexedDB, "open")
  await expect(openDocumentDrafts("h", "w", "p", { maxDraftBytes: 128 * 1024 * 1024 + 1 })).rejects.toBeInstanceOf(DocumentStorageError)
  expect(open).not.toHaveBeenCalled()
  const store = await openDocumentDrafts("h", "w", "p", { maxDraftBytes: 128 * 1024 * 1024 })
  expect(open).toHaveBeenCalledOnce()
  store.close()
})

// A browser refuses the row at the put or only as the transaction ends.
it.each([["put", "QuotaExceededError", true], ["commit", "QuotaExceededError", true], ["put", "UnknownError", false], ["commit", "UnknownError", false]] as const)("a draft refused at %s with %s: no room is %s", async (when, name, full) => {
  vi.stubGlobal("navigator", {})
  const refused = { name }
  const db = { close: vi.fn(), transaction: () => {
    const tx = { objectStore: () => ({ put: () => ({}) }), error: null as unknown, abort: vi.fn(),
      onabort: null as null | (() => void), onerror: null as null | ((event: unknown) => void) }
    queueMicrotask(() => { if (when === "put") tx.onerror?.({ target: { error: refused } }); else { tx.error = refused; tx.onabort?.() } })
    return tx
  } }
  vi.stubGlobal("indexedDB", { open: () => {
    const request = { result: db, onsuccess: null as null | (() => void) }
    queueMicrotask(() => request.onsuccess?.())
    return request
  } })
  const store = await openDocumentDrafts("h", "w", "p")
  const error = await store.put({ id: "d", schema: 1, epoch: "native", attempted: false, update: "", snapshot: "x" }).catch(e => e)
  expect(error).toBeInstanceOf(DocumentStorageError)
  expect(error instanceof DocumentStorageFull).toBe(full)
  store.close()
})
