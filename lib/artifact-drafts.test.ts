import { afterEach, beforeEach, expect, it, vi } from "vitest"

// Lane/storage tests use an identity cipher; actual cryptography and admission
// are exercised in local-draft-seal and the real-browser retention tests.
const sealed = vi.hoisted(() => vi.fn((_raw: string) => true))
const decrypt = vi.hoisted(() => vi.fn(async (text: string) => text))
vi.mock("./local-draft-seal", () => ({
 // The real cipher asks /pages/@<page>/draft-key, which accepts only this Page identity.
 createLocalDraftCipher: async (scope: { page: string }) => { if (!/^[A-Za-z0-9_-]{1,128}$/.test(scope.page)) throw new Error("draft-key 400: immutable Page reference required"); return { seal: async (text: string) => text, open: decrypt, close() {} } },
 forgetLocalDraftPage() {}, isSealedLocalDraft: sealed,
 LocalDraftReadRevoked: class extends Error {},
}))
type Drafts = typeof import("./artifact-drafts")
type Row = [string, string, string, string]

/** Durable map that only changes when a write is explicitly flushed, like a disk. */
function durableStore() {
  const disk = new Map<string, string>()
  const pending: (() => void)[] = []
  const store = {
    disk,
    migrate: async (row: Row, expected: { text: string } | undefined, text: string, _revision: string, current: () => boolean) => {
      if (disk.get(JSON.stringify(row)) !== expected?.text || !current()) return false
      await store.put(row, text)
      return true
    },
    capture: vi.fn(async () => []),
    removeCaptured: vi.fn(async () => {}),
    auto: true,
    puts: [] as string[],
    flush() { for (const done of pending.splice(0)) done() },
    get: vi.fn(async (row: Row) => disk.get(JSON.stringify(row))),
    put: vi.fn((row: Row, text: string) => {
      store.puts.push(text)
      return new Promise<void>(resolve => {
        const done = () => { disk.set(JSON.stringify(row), text); resolve() }
        if (store.auto) done(); else pending.push(done)
      })
    }),
    delete: vi.fn(async (row: Row) => { disk.delete(JSON.stringify(row)) }),
    purge: vi.fn(async (keep: string | null) => { for (const key of [...disk.keys()]) if (keep === null || JSON.parse(key)[0] !== keep) disk.delete(key) }),
  }
  return store
}

const local = new Map<string, string>()
async function load(): Promise<Drafts> { vi.resetModules(); return import("./artifact-drafts") }
beforeEach(() => {
  sealed.mockImplementation(() => true)
  local.clear()
  vi.mocked(localStorage.getItem).mockImplementation(key => local.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { local.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation(key => { local.delete(key) })
})
afterEach(() => { vi.unstubAllGlobals(); vi.mocked(localStorage.getItem).mockReset().mockReturnValue(null) })

it("resolves a write only once the durable store has it, so a crash after the await keeps the draft", async () => {
  const store = durableStore(); store.auto = false
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  let done = false
  const written = drafts.writeArtifactDraft(key, "typed").then(() => { done = true })
  await vi.waitFor(() => expect(store.put).toHaveBeenCalled())
  expect(done).toBe(false)
  expect(store.disk.size).toBe(0)
  store.flush(); await written
  // Crash: a fresh module instance has only what reached the durable store.
  const reloaded = await load(); reloaded.setArtifactDraftStore(store)
  await expect(reloaded.readArtifactDraft(key)).resolves.toBe("typed")
  expect(local.size).toBe(0)
})

it("coalesces typing behind the running write and keeps the latest text", async () => {
  const store = durableStore(); store.auto = false
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "demo")!
  const first = drafts.writeArtifactDraft(key, "a")
  await vi.waitFor(() => expect(store.put).toHaveBeenCalledTimes(1))
  const later = [drafts.writeArtifactDraft(key, "ab"), drafts.writeArtifactDraft(key, "abc")]
  store.flush(); await first
  await vi.waitFor(() => expect(store.put).toHaveBeenCalledTimes(2))
  store.flush(); await Promise.all(later)
  expect(store.puts).toEqual(["a", "abc"])
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("abc")
  await drafts.writeArtifactDraft(key, "")
  expect(store.disk.size).toBe(0)
})

it("moves a draft written by an older build out of localStorage once", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  local.set("artifact-source:alice:w:demo", "{\"legacy\":true}")
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("{\"legacy\":true}")
  await vi.waitFor(() => expect(local.has("artifact-source:alice:w:demo")).toBe(false))
  expect(store.disk.get(JSON.stringify(["alice", "artifact-source", "w", "demo"]))).toBe("{\"legacy\":true}")
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("{\"legacy\":true}")
})

it("never offers one person's draft to another", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  await drafts.writeArtifactDraft(drafts.artifactDraftKey("artifact-viewer-comment", "alice", "w", "p1")!, "Alice private")
  local.set("artifact-viewer-comment:alice:w:p1", "Alice legacy")
  await expect(drafts.readArtifactDraft(drafts.artifactDraftKey("artifact-viewer-comment", "bob", "w", "p1")!)).resolves.toBe("")
  expect(drafts.artifactDraftKey("artifact-source", undefined, "w", "demo")).toBeNull()
})

it("deletes every draft on sign-out and other people's drafts on an identity change, including localStorage", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const alice = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  const bob = drafts.artifactDraftKey("artifact-comment", "bob", "w", "demo")!
  await drafts.writeArtifactDraft(alice, "Alice source")
  await drafts.writeArtifactDraft(bob, "Bob comment")
  local.set("artifact-comment:bob:w:x", "Bob legacy"); local.set("artifact-source:alice:w:x", "Alice legacy"); local.set("unrelated", "kept")
  const localKeys = vi.spyOn(Object, "keys").mockImplementation(((target: object) => target === localStorage ? [...local.keys()] : Reflect.ownKeys(target).filter((k): k is string => typeof k === "string")) as typeof Object.keys)
  try {
    await drafts.purgeOtherArtifactDrafts("alice")
    await expect(drafts.readArtifactDraft(bob)).resolves.toBe("")
    await expect(drafts.readArtifactDraft(alice)).resolves.toBe("Alice source")
    expect([...local.keys()].sort()).toEqual(["artifact-source:alice:w:x", "unrelated"])
    await drafts.purgeOtherArtifactDrafts(null)
    await expect(drafts.readArtifactDraft(alice)).resolves.toBe("")
    expect([...local.keys()]).toEqual(["unrelated"])
  } finally { localKeys.mockRestore() }
})

it("waits for a pending write before purging so it cannot recreate the draft", async () => {
  const store = durableStore(); store.auto = false
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  const written = drafts.writeArtifactDraft(key, "late")
  await vi.waitFor(() => expect(store.put).toHaveBeenCalled())
  const purged = drafts.purgeOtherArtifactDrafts(null)
  await Promise.resolve()
  expect(store.purge).not.toHaveBeenCalled()
  store.flush(); await written; await purged
  expect(store.disk.size).toBe(0)
})

it("falls back to localStorage when IndexedDB is unavailable, and reports a refused write", async () => {
  const drafts = await load()
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "demo")!
  await drafts.writeArtifactDraft(key, "fallback")
  expect(local.get("artifact-comment:alice:w:demo")).toBe("fallback")
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("fallback")
  vi.mocked(localStorage.setItem).mockImplementation(() => { throw new Error("QuotaExceededError") })
  await expect(drafts.writeArtifactDraft(key, "too much")).rejects.toThrow()
})

/** Minimal IndexedDB: transactions complete only when flushed, and record their options. */
function fakeIndexedDB() {
  const rows = new Map<string, { key: Row; text: string }>()
  const transactions: { mode: string; options: unknown; complete: () => void }[] = []
  const request = <T>(result?: T) => ({ result } as { result: T | undefined; onsuccess?: () => void })
  const db = {
    createObjectStore: vi.fn(),
    close: vi.fn(),
    transaction(_name: string, mode: string, options?: unknown) {
      const staged: (() => void)[] = []
      const tx = {
        oncomplete: null as null | (() => void), onabort: null as null | (() => void), onerror: null as null | (() => void),
        abort: vi.fn(),
        objectStore: () => ({
          get: (key: Row) => request(rows.get(JSON.stringify(key))),
          put: (row: { key: Row; text: string }) => { staged.push(() => rows.set(JSON.stringify(row.key), row)); return request() },
          delete: (key: Row) => { staged.push(() => rows.delete(JSON.stringify(key))); return request() },
          clear: () => { staged.push(() => rows.clear()); return request() },
          openCursor: () => request(),
        }),
      }
      const entry = { mode, options, complete: () => { for (const apply of staged) apply(); tx.oncomplete?.() } }
      transactions.push(entry)
      if (mode === "readonly") queueMicrotask(entry.complete)
      return tx
    },
  }
  const factory = {
    open: vi.fn(() => {
      const opening = { result: db, onupgradeneeded: null as null | (() => void), onsuccess: null as null | (() => void), onerror: null, onblocked: null }
      queueMicrotask(() => { opening.onupgradeneeded?.(); opening.onsuccess?.() })
      return opening
    }),
  }
  return { factory, rows, transactions }
}

it("uses strict-durability IndexedDB transactions and resolves only on their completion", async () => {
  const idb = fakeIndexedDB()
  vi.stubGlobal("indexedDB", idb.factory)
  const drafts = await load()
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  let done = false
  const written = drafts.writeArtifactDraft(key, "strict").then(() => { done = true })
  await vi.waitFor(() => expect(idb.transactions.some(t => t.mode === "readwrite")).toBe(true))
  const write = idb.transactions.find(t => t.mode === "readwrite")!
  expect(write.options).toEqual({ durability: "strict" })
  await Promise.resolve()
  expect(done).toBe(false)
  write.complete(); await written
  expect(idb.rows.get(JSON.stringify(["alice", "artifact-source", "w", "demo"]))?.text).toBe("strict")
  expect(idb.factory.open).toHaveBeenCalledWith("crewship-artifact-drafts", 1)
})

it("rejects a failed durable read instead of reporting an empty draft, and keeps the stored copy", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "demo")!
  await drafts.writeArtifactDraft(key, "Unsent comment")
  store.get.mockRejectedValueOnce(new Error("open timed out"))
  await expect(drafts.loadArtifactDraft(key)).rejects.toThrow()
  expect(store.disk.get(JSON.stringify(["alice", "artifact-comment", "w", "demo"]))).toBe("Unsent comment")
  await expect(drafts.loadArtifactDraft(key)).resolves.toBe("Unsent comment")
})

it("drains accepted queued writes on expiry and refuses later writes while retaining recovery rows", async () => {
  const store = durableStore(); store.auto = false
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "demo")!
  const first = drafts.writeArtifactDraft(key, "a")
  await vi.waitFor(() => expect(store.put).toHaveBeenCalledTimes(1))
  // Queued behind the running write when sign-out starts.
  const queued = drafts.writeArtifactDraft(key, "ab")
  const purged = drafts.suspendOtherArtifactDrafts(null)
  store.flush(); await first
  await vi.waitFor(() => expect(store.put).toHaveBeenCalledTimes(2))
  store.flush(); await queued; await purged
  expect(store.puts).toEqual(["a", "ab"])
  // A keystroke that arrives after sign-out (another tab, a stale effect).
  await expect(drafts.writeArtifactDraft(key, "late")).rejects.toThrow()
  expect([...store.disk.values()]).toEqual(["ab"])
  await expect(drafts.loadArtifactDraft(key)).resolves.toBe("")
  // The next person to sign in writes normally; the previous one stays retired.
  await drafts.suspendOtherArtifactDrafts("bob")
  store.auto = true
  await drafts.writeArtifactDraft(drafts.artifactDraftKey("artifact-source", "bob", "w", "demo")!, "Bob")
  await expect(drafts.writeArtifactDraft(key, "Alice again")).rejects.toThrow()
  expect([...store.disk.values()]).toEqual(["ab", "Bob"])
})

it("serialises identity purges so an older sign-out cannot delete the next person's draft", async () => {
  const store = durableStore()
  let finishClear!: () => void
  const clearing = new Promise<void>(resolve => { finishClear = resolve })
  store.purge.mockImplementationOnce(async () => { await clearing; store.disk.clear() })
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const signedOut = drafts.purgeOtherArtifactDrafts(null)
  const signedIn = drafts.purgeOtherArtifactDrafts("bob")
  const bob = drafts.artifactDraftKey("artifact-comment", "bob", "w", "demo")!
  const written = drafts.writeArtifactDraft(bob, "Bob comment")
  finishClear(); await signedOut; await signedIn; await written
  await expect(drafts.loadArtifactDraft(bob)).resolves.toBe("Bob comment")
})

it("also deletes Design canvas and Design comment drafts from localStorage on sign-out and identity change", async () => {
  const drafts = await load(); drafts.setArtifactDraftStore(durableStore())
  for (const name of ["crewship-design:v2:alice:w:p", "design-comment:v2:alice:w:p", "crewship-design:alice:w:slug", "crewship-design:v2:bob:w:p", "design-comment:v2:bob:w:p", "unrelated"]) local.set(name, "x")
  const localKeys = vi.spyOn(Object, "keys").mockImplementation(((target: object) => target === localStorage ? [...local.keys()] : Reflect.ownKeys(target).filter((k): k is string => typeof k === "string")) as typeof Object.keys)
  try {
    await drafts.purgeOtherArtifactDrafts("bob")
    expect([...local.keys()].sort()).toEqual(["crewship-design:v2:bob:w:p", "design-comment:v2:bob:w:p", "unrelated"])
    await drafts.purgeOtherArtifactDrafts(null)
    expect([...local.keys()]).toEqual(["unrelated"])
  } finally { localKeys.mockRestore() }
})

it("tolerates unreachable localStorage: sign-out and settle still complete, capture reports nothing", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const blocked = vi.spyOn(Object, "keys").mockImplementation(((target: object) => {
    if (target === localStorage) throw new DOMException("blocked site storage", "SecurityError")
    return Reflect.ownKeys(target).filter((k): k is string => typeof k === "string")
  }) as typeof Object.keys)
  try {
    expect(drafts.captureLegacyLocalDrafts()).toEqual([])
    await expect(drafts.suspendOtherArtifactDrafts(null)).resolves.toBeUndefined()
    await expect(drafts.suspendOtherArtifactDrafts("bob")).resolves.toBeUndefined()
    expect(() => drafts.removeCapturedLegacyLocalDrafts([{ key: "crewship-design:alice", text: "x" }])).not.toThrow()
  } finally { blocked.mockRestore() }
})

it("capture tolerates a localStorage getter that throws", async () => {
  const drafts = await load()
  const original = Object.getOwnPropertyDescriptor(globalThis, "localStorage")
  Object.defineProperty(globalThis, "localStorage", { configurable: true, get() { throw new DOMException("blocked site storage", "SecurityError") } })
  try {
    expect(drafts.captureLegacyLocalDrafts()).toEqual([])
    expect(() => drafts.removeCapturedLegacyLocalDrafts([{ key: "crewship-design:alice", text: "x" }])).not.toThrow()
  } finally { if (original) Object.defineProperty(globalThis, "localStorage", original) }
})

it("G4 r4 blocker 2: an older failed write never overwrites a later successful merge when the lane retires", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("wordcraft-pending", "alice", "w", "page_1")!
  store.disk.set(key, "BASE")
  // The write fails everywhere (IndexedDB and the localStorage fallback): the lane keeps it as failed.
  store.put.mockImplementationOnce(async () => { throw new Error("quota") })
  vi.mocked(localStorage.setItem).mockImplementationOnce(() => { throw new Error("quota") })
  await expect(drafts.writeArtifactDraft(key, "OLD")).rejects.toThrow()
  // Storage recovered: a stop merges its originals into the stored draft.
  await expect(drafts.mergeArtifactDraft(key, existing => `${existing}+NEW`)).resolves.toBe("BASE+NEW")
  expect(store.disk.get(key)).toBe("BASE+NEW")
  // Identity retirement must not replay the older failed value over the merge.
  await drafts.suspendOtherArtifactDrafts("bob")
  expect(store.disk.get(key)).toBe("BASE+NEW")
})

// G4 B17: a draft that only reached the localStorage fallback (IndexedDB refused the write)
// must still disappear when the person saves, discards or signs out.
function failingStore() {
  const store = durableStore()
  store.put.mockImplementation(async () => { throw new Error("IndexedDB refused") })
  // Like the real IndexedDB store: a revision read that succeeds (nothing stored).
  return Object.assign(store, { read: async (row: Row) => { const text = store.disk.get(JSON.stringify(row)); return text === undefined ? undefined : { text } } })
}
it("removes the localStorage fallback when a saved or discarded draft is cleared (G4 B17)", async () => {
  const drafts = await load(); drafts.setArtifactDraftStore(failingStore())
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "typed")
  expect(local.get("artifact-source:alice:w:page")).toBe("typed")
  await drafts.clearArtifactDraft(key, "typed", drafts.artifactDraftRevision(key))
  expect(local.has("artifact-source:alice:w:page")).toBe(false)
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("")
})
it("keeps a newer fallback copy when an older save acknowledgement clears (G4 B17)", async () => {
  const drafts = await load(); drafts.setArtifactDraftStore(failingStore())
  const key = drafts.artifactDraftKey("artifact-source", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "first")
  const revision = drafts.artifactDraftRevision(key)
  await drafts.writeArtifactDraft(key, "second")
  await drafts.clearArtifactDraft(key, "first", revision)
  expect(local.get("artifact-source:alice:w:page")).toBe("second")
})
it("includes sealed localStorage fallback copies in the sign-out capture only when asked (G4 B17)", async () => {
  const drafts = await load()
  local.set("artifact-comment:alice:w:page", "sealed-fallback")
  Object.defineProperty(localStorage, "length", { configurable: true, value: 0 })
  const keys = vi.spyOn(Object, "keys").mockImplementation(((target: object) => target === localStorage ? [...local.keys()] : Reflect.ownKeys(target).filter((k): k is string => typeof k === "string")) as typeof Object.keys)
  try {
    expect(drafts.captureLegacyLocalDrafts("alice")).toEqual([])
    const captured = drafts.captureLegacyLocalDrafts("alice", true)
    expect(captured).toEqual([{ key: "artifact-comment:alice:w:page", text: "sealed-fallback" }])
    drafts.removeCapturedLegacyLocalDrafts(captured)
    expect(local.has("artifact-comment:alice:w:page")).toBe(false)
  } finally { keys.mockRestore() }
})

it("loads a draft from IndexedDB while the localStorage getter throws (G4 B18)", async () => {
  const store = durableStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("design-canvas", "alice", "w", "page")!
  store.disk.set(JSON.stringify(["alice", "design-canvas", "w", "page"]), "from disk")
  const original = Object.getOwnPropertyDescriptor(globalThis, "localStorage")
  Object.defineProperty(globalThis, "localStorage", { configurable: true, get() { throw new DOMException("blocked site storage", "SecurityError") } })
  try {
    await expect(drafts.loadArtifactDraft(key)).resolves.toBe("from disk")
  } finally { if (original) Object.defineProperty(globalThis, "localStorage", original) }
})

// G4 B22: two tabs share one draft key; an older tab's cancel/send must not delete the newer tab's text.
it("does not let an older tab's clear delete a newer tab's draft (G4 B22, mitigated by revision-guarded clear)", async () => {
  const disk = new Map<string, { text: string; revision?: string }>()
  const store = {
    capture: async () => [], purge: async () => {},
    get: async (row: Row) => disk.get(JSON.stringify(row))?.text,
    read: async (row: Row) => disk.get(JSON.stringify(row)),
    put: async (row: Row, text: string, revision?: string) => { disk.set(JSON.stringify(row), { text, revision }) },
    delete: async (row: Row) => { disk.delete(JSON.stringify(row)) },
    removeCaptured: async (rows: { row: Row; revision: string | null }[]) => { for (const r of rows) if (disk.get(JSON.stringify(r.row))?.revision === r.revision) disk.delete(JSON.stringify(r.row)) },
  }
  const tabA = await load(); tabA.setArtifactDraftStore(store)
  const key = tabA.artifactDraftKey("artifact-viewer-comment", "alice", "w", "page")!
  await tabA.writeArtifactDraft(key, "older")
  const revision = tabA.artifactDraftRevision(key)
  const tabB = await load(); tabB.setArtifactDraftStore(store)
  await tabB.writeArtifactDraft(key, "newer")
  await tabA.clearArtifactDraft(key, "older", revision)
  expect(disk.get(JSON.stringify(["alice", "artifact-viewer-comment", "w", "page"]))?.text).toBe("newer")
})

// Codex #4690 B2: an older revision already in IndexedDB must not come back once the newer fallback copy is cleared.
it("clearing a fallback copy also removes the older IndexedDB revision it replaced (Codex #4690 B2)", async () => {
  const disk = new Map<string, { text: string; revision?: string }>()
  let refuse = false
  const store = {
    capture: async () => [], purge: async () => {},
    get: async (row: Row) => disk.get(JSON.stringify(row))?.text,
    read: async (row: Row) => disk.get(JSON.stringify(row)),
    put: async (row: Row, text: string, revision?: string) => { if (refuse) throw new Error("IndexedDB refused"); disk.set(JSON.stringify(row), { text, revision }) },
    delete: async (row: Row) => { disk.delete(JSON.stringify(row)) },
    removeCaptured: async (rows: { row: Row; revision: string | null }[]) => { for (const r of rows) if (disk.get(JSON.stringify(r.row))?.revision === r.revision) disk.delete(JSON.stringify(r.row)) },
  }
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "older A")
  refuse = true
  await drafts.writeArtifactDraft(key, "newer B")
  expect(local.get("artifact-comment:alice:w:page")).toBe("newer B")
  await drafts.clearArtifactDraft(key, "newer B", drafts.artifactDraftRevision(key))
  expect(local.has("artifact-comment:alice:w:page")).toBe(false)
  expect(disk.has(JSON.stringify(["alice", "artifact-comment", "w", "page"]))).toBe(false)
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("")
})

function revisionStore() {
  const disk = new Map<string, { text: string; revision?: string }>()
  const store = {
    migrate: async (row: Row, expected: { text: string; revision?: string } | undefined, text: string, revision: string, current: () => boolean) => {
      const value = disk.get(JSON.stringify(row))
      if (value?.revision !== expected?.revision || value?.text !== expected?.text || !current()) return false
      await store.put(row, text, revision)
      return true
    },
    disk, refuse: false as boolean, beforeRefuse: undefined as undefined | (() => void), removeFails: false as boolean,
    capture: async () => [], purge: async () => {},
    get: async (row: Row) => disk.get(JSON.stringify(row))?.text,
    read: async (row: Row) => disk.get(JSON.stringify(row)),
    put: async (row: Row, text: string, revision?: string) => { if (store.refuse) { store.beforeRefuse?.(); throw new Error("IndexedDB refused") } disk.set(JSON.stringify(row), { text, revision }) },
    delete: async (row: Row) => { disk.delete(JSON.stringify(row)) },
    removeCaptured: async (rows: { row: Row; revision: string | null }[]) => { if (store.removeFails) throw new Error("IndexedDB delete failed"); for (const r of rows) if (disk.get(JSON.stringify(r.row))?.revision === r.revision) disk.delete(JSON.stringify(r.row)) },
  }
  return store
}
const ROW = JSON.stringify(["alice", "artifact-comment", "w", "page"])

it("a newer draft another tab stored while this tab's write failed survives clearing this tab's fallback (Codex #4690 r2 B1)", async () => {
  const store = revisionStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "older A")
  store.refuse = true
  // Tab B's newer write lands in IndexedDB while this tab's put is failing.
  store.beforeRefuse = () => { store.disk.set(ROW, { text: "tab B newer", revision: "rev-b" }); store.beforeRefuse = undefined }
  await drafts.writeArtifactDraft(key, "this tab")
  await drafts.clearArtifactDraft(key, "this tab", drafts.artifactDraftRevision(key))
  expect(store.disk.get(ROW)?.text).toBe("tab B newer")
})

it("a failed IndexedDB delete keeps the newer fallback copy instead of resurrecting the older revision (Codex #4690 r2 B2)", async () => {
  const store = revisionStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "older A")
  store.refuse = true
  await drafts.writeArtifactDraft(key, "newer B")
  store.removeFails = true
  await drafts.clearArtifactDraft(key, "newer B", drafts.artifactDraftRevision(key)).catch(() => {})
  expect(local.get("artifact-comment:alice:w:page")).toBe("newer B")
  await expect(drafts.readArtifactDraft(key)).resolves.toBe("newer B")
})

it("an unknown superseded revision keeps the fallback copy: IndexedDB A, fallback B, read and put fail, clear, reopen offers B (Codex #4690 r3)", async () => {
  const store = revisionStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "older A")
  const read = store.read
  store.read = async () => { throw new Error("IndexedDB read failed") }
  store.refuse = true
  await drafts.writeArtifactDraft(key, "newer B")
  await drafts.clearArtifactDraft(key, "newer B", drafts.artifactDraftRevision(key))
  // IndexedDB works again; the older revision must not be what reopening finds.
  store.read = read; store.refuse = false
  expect(local.get("artifact-comment:alice:w:page")).toBe("newer B")
  const reopened = await load(); reopened.setArtifactDraftStore(store)
  await expect(reopened.readArtifactDraft(key)).resolves.toBe("newer B")
})

it("a verified read revocation still removes a fallback copy whose superseded revision is unknown (Codex #4690 r3)", async () => {
  const store = revisionStore()
  const drafts = await load(); drafts.setArtifactDraftStore(store)
  const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await drafts.writeArtifactDraft(key, "older A")
  store.read = async () => { throw new Error("IndexedDB read failed") }
  store.refuse = true
  await drafts.writeArtifactDraft(key, "newer B")
  await drafts.purgeLocalDraftPage({ human: "alice", workspace: "w", page: "page" })
  expect(local.has("artifact-comment:alice:w:page")).toBe(false)
})

it("retires an admitted capture when the draft is loaded again: a store or clear must not load", async () => {
 const store = durableStore()
 const drafts = await load()
 drafts.setArtifactDraftStore(store as never)
 const key = drafts.artifactDraftKey("design-canvas", "alice", "w", "page")!
 await drafts.loadArtifactDraft(key)
 const capture = drafts.admittedArtifactDraftMerge(key, () => "captured", parts => parts.join(""))
 await expect(capture()).resolves.toBe("captured")
 await drafts.loadArtifactDraft(key)
 await expect(capture()).rejects.toThrow("no longer signed in")
})

it("merges an admitted capture into what the row holds", async () => {
 const store = durableStore()
 const drafts = await load()
 drafts.setArtifactDraftStore(store as never)
 const key = drafts.artifactDraftKey("design-canvas", "alice", "w", "page")!
 await drafts.writeArtifactDraft(key, "other tab")
 await drafts.loadArtifactDraft(key)
 const capture = drafts.admittedArtifactDraftMerge(key, existing => `${existing}+mine`, parts => parts.join("|"))
 await expect(capture()).resolves.toBe("other tab+mine")
 await expect(drafts.loadArtifactDraft(key)).resolves.toBe("other tab+mine")
})

it("keeps reading a slow draft quietly for half a minute, then reports it once and stops", async () => {
  vi.useFakeTimers()
  try {
    const store = durableStore(); const drafts = await load(); drafts.setArtifactDraftStore(store)
    const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "demo")!
    await drafts.writeArtifactDraft(key, "Stored")
    store.get.mockRejectedValue(new Error("too slow"))
    const read = vi.fn(), failed = vi.fn()
    drafts.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(29_900)
    expect(store.get.mock.calls.length).toBeGreaterThan(3)
    expect(failed).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(200)
    expect(failed.mock.calls).toEqual([[false]])
    const asked = store.get.mock.calls.length
    store.get.mockImplementation(async row => store.disk.get(JSON.stringify(row)))
    await vi.advanceTimersByTimeAsync(60_000)
    expect(store.get.mock.calls.length).toBe(asked)
    expect(read).not.toHaveBeenCalled()
    expect(failed).toHaveBeenCalledTimes(1)
    drafts.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(0)
    expect(read.mock.calls).toEqual([["Stored"]])
    expect(store.puts).toEqual(["Stored"])
  } finally { vi.useRealTimers() }
})

it("reports removed read access at once and stops for good when closed", async () => {
  vi.useFakeTimers()
  try {
    const store = durableStore(); const drafts = await load(); drafts.setArtifactDraftStore(store)
    const { LocalDraftReadRevoked } = await import("./local-draft-seal")
    const key = drafts.artifactDraftKey("artifact-comment", "alice", "w", "demo")!
    const read = vi.fn(), failed = vi.fn()
    store.capture.mockRejectedValueOnce(new LocalDraftReadRevoked("removed"))
    drafts.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(60_000)
    expect(failed.mock.calls).toEqual([[true]])
    expect(store.capture).toHaveBeenCalledTimes(1)
    store.get.mockRejectedValue(new Error("too slow"))
    const stop = drafts.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(3_000); stop()
    const asked = store.get.mock.calls.length
    await vi.advanceTimersByTimeAsync(60_000)
    expect(store.get.mock.calls.length).toBe(asked)
    expect(failed).toHaveBeenCalledTimes(1)
    expect(read).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})

it("does not migrate a delayed local copy over another tab's newer draft", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const b = await load(); b.setArtifactDraftStore(store)
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  local.set("artifact-comment:alice:w:page", "old")
  const paused = Promise.withResolvers<string>()
  decrypt.mockImplementationOnce(() => paused.promise)
  const reading = a.readArtifactDraft(key)
  await vi.waitFor(() => expect(decrypt).toHaveReturnedWith(paused.promise))
  expect(await b.loadArtifactDraft(key)).toBe("old")
  await b.writeArtifactDraft(key, "new")
  const newer = store.disk.get(ROW)
  paused.resolve("old")
  const result = await reading
  expect(store.disk.get(ROW)).toEqual(newer)
  expect(result).not.toBe("old")
  expect(await a.loadArtifactDraft(key)).toBe("new")
})

it("pins a send acknowledgement to its original revision across a same-text reload", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const b = await load(); b.setArtifactDraftStore(store)
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await a.writeArtifactDraft(key, "X")
  const sent = a.artifactDraftRevision(key)
  await b.writeArtifactDraft(key, "X")
  const newer = store.disk.get(ROW)
  const paused = Promise.withResolvers<string>()
  decrypt.mockImplementationOnce(() => paused.promise)
  const reading = a.loadArtifactDraft(key)
  await vi.waitFor(() => expect(decrypt).toHaveReturnedWith(paused.promise))
  paused.resolve("X")
  expect(await reading).toBe("X")
  await a.clearArtifactDraft(key, "X", sent)
  expect(store.disk.get(ROW)).toEqual(newer)
  await a.clearArtifactDraft(key, "X", a.artifactDraftRevision(key))
  expect(store.disk.has(ROW)).toBe(false)
})

it("compares the database revision even when the local copy and stored text are unchanged", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  local.set("artifact-comment:alice:w:page", "fallback")
  store.disk.set(ROW, { text: "X", revision: "first" })
  const paused = Promise.withResolvers<string>()
  decrypt.mockImplementationOnce(() => paused.promise)
  const reading = a.loadArtifactDraft(key)
  await vi.waitFor(() => expect(decrypt).toHaveReturnedWith(paused.promise))
  store.disk.set(ROW, { text: "X", revision: "second" })
  paused.resolve("fallback")
  await expect(reading).rejects.toThrow("changed")
  expect(store.disk.get(ROW)).toEqual({ text: "X", revision: "second" })
  expect(local.get("artifact-comment:alice:w:page")).toBe("fallback")
})

it("does not migrate after the field has stopped waiting for decryption", async () => {
  vi.useFakeTimers()
  try {
    const store = revisionStore()
    const a = await load(); a.setArtifactDraftStore(store)
    const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
    local.set("artifact-comment:alice:w:page", "old")
    const paused = Promise.withResolvers<string>()
    decrypt.mockImplementationOnce(() => paused.promise)
    const read = vi.fn(), failed = vi.fn()
    a.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(30_000)
    expect(decrypt).toHaveReturnedWith(paused.promise)
    expect(failed.mock.calls).toEqual([[false]])
    paused.resolve("old")
    await vi.advanceTimersByTimeAsync(100)
    expect(read).not.toHaveBeenCalled()
    expect(store.disk.has(ROW)).toBe(false)
    expect(local.get("artifact-comment:alice:w:page")).toBe("old")
  } finally { vi.useRealTimers() }
})

it("stops automatic retries after a revision conflict and preserves both copies on reopen", async () => {
  vi.useFakeTimers()
  try {
    const store = revisionStore()
    const a = await load(); a.setArtifactDraftStore(store)
    const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
    local.set("artifact-comment:alice:w:page", "old")
    const paused = Promise.withResolvers<string>()
    decrypt.mockImplementationOnce(() => paused.promise)
    const read = vi.fn(), failed = vi.fn()
    a.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(0)
    expect(decrypt).toHaveReturnedWith(paused.promise)
    store.disk.set(ROW, { text: "new", revision: "other-tab" })
    paused.resolve("old")
    await vi.advanceTimersByTimeAsync(31_000)
    expect(store.disk.get(ROW)).toEqual({ text: "new", revision: "other-tab" })
    expect(local.get("artifact-comment:alice:w:page")).toBe("old")
    expect(read).not.toHaveBeenCalled()
    expect(failed.mock.calls).toEqual([[false]])
    const b = await load(); b.setArtifactDraftStore(store)
    b.openArtifactDraft(key, { read, failed })
    await vi.advanceTimersByTimeAsync(31_000)
    expect(store.disk.get(ROW)).toEqual({ text: "new", revision: "other-tab" })
    expect(local.get("artifact-comment:alice:w:page")).toBe("old")
    expect(read).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})

it.each(["absent", "refused"])("recovers an authorized plaintext comment with IndexedDB %s without replacing its source", async mode => {
  vi.stubGlobal("indexedDB", undefined)
  const a = await load()
  const store = revisionStore()
  if (mode === "refused") { store.refuse = true; a.setArtifactDraftStore(store) }
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  sealed.mockReturnValue(false)
  local.set("artifact-comment:alice:w:page", "plain comment")
  await expect(a.loadArtifactDraft(key)).resolves.toBe("plain comment")
  await expect(a.loadArtifactDraft(a.artifactDraftKey("artifact-comment", "bob", "w", "page")!)).resolves.toBe("")
  expect(local.get("artifact-comment:alice:w:page")).toBe("plain comment")
  expect(store.disk.size).toBe(0)
})

it("clears the same revision after reload and follows its fallback migration during send", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  await a.writeArtifactDraft(key, "first")
  const first = a.artifactDraftRevision(key)
  await a.loadArtifactDraft(key)
  await a.clearArtifactDraft(key, "first", first)
  expect(store.disk.has(ROW)).toBe(false)
  store.refuse = true
  await a.writeArtifactDraft(key, "second")
  const second = a.artifactDraftRevision(key)
  store.refuse = false
  await a.loadArtifactDraft(key)
  expect(store.disk.get(ROW)?.text).toBe("second")
  expect(a.artifactDraftRevision(key)).toBe(second)
  await a.clearArtifactDraft(key, "second", second)
  expect(store.disk.has(ROW)).toBe(false)
})

it("clears the sent fallback migrated in another tab but keeps a later edit", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const b = await load(); b.setArtifactDraftStore(store)
  const key = a.artifactDraftKey("artifact-comment", "alice", "w", "page")!
  for (const edit of [false, true]) {
    store.refuse = true
    await a.writeArtifactDraft(key, "sent")
    const sent = a.artifactDraftRevision(key)
    store.refuse = false
    await b.loadArtifactDraft(key)
    if (edit) await b.writeArtifactDraft(key, "edited")
    await a.clearArtifactDraft(key, "sent", sent)
    expect(store.disk.get(ROW)?.text).toBe(edit ? "edited" : undefined)
  }
})

it("withholds both copies if opening the database copy revokes access", async () => {
  const store = revisionStore()
  const a = await load(); a.setArtifactDraftStore(store)
  const { LocalDraftReadRevoked } = await import("./local-draft-seal")
  const key = a.artifactDraftKey("design-comment", "alice", "w", "page")!
  local.set("design-comment:alice:w:page", "local")
  store.disk.set(key, { text: "database", revision: "another" })
  decrypt.mockResolvedValueOnce("local").mockRejectedValueOnce(new LocalDraftReadRevoked("removed"))
  const read = vi.fn(), recover = vi.fn(), conflict = vi.fn(), failed = vi.fn()
  a.openArtifactDraft(key, { read, recover, conflict, failed })
  await vi.waitFor(() => expect(failed.mock.calls).toEqual([[true]]))
  expect(read).not.toHaveBeenCalled()
  expect(recover).not.toHaveBeenCalled()
  expect(conflict).not.toHaveBeenCalled()
})
