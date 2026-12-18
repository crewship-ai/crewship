// @vitest-environment node
// 2026-12-17, round 5 on dev2. D11: a Sheet draft opened again in a new editor (back after a lost network,
// or Restore) was refused as outside_edit_scope: the editor starts with nothing changed, so the save named
// none of the draft's cells. The draft now keeps its touched cells, and the restored editor names them until
// the first receipt (over a newer version, counted from the version the draft was made on). D12: offline,
// or while a save is still on its way, the draft is written to the journal shortly after an edit, and the
// host is told when every edit is kept. D13: a save still on its way stays "saving".
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeDraft, NativeDraftJournal } from "./native-draft"
import { createSingleEditorSave, LOCAL_CAPTURE_MS, NativeSaveError, type NativeSaveRequest, type NativeSaveState, type SingleEditorSaveOptions } from "./single-editor-save"

// WebCrypto's digest finishes on Node's thread pool, outside the fake clock: a slow runner could
// let advanceTimersByTimeAsync return before a capture was hashed, and the autosave it then arms
// would come due after the test stopped advancing. The same SHA-256, answered in a microtask,
// keeps every step on the fake clock.
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
beforeEach(() => vi.stubGlobal("crypto", { getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } }))
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })
const deferred = <T>() => { let resolve!: (value: T) => void; const promise = new Promise<T>(done => { resolve = done }); return { promise, resolve } }
const receipt = (r: NativeSaveRequest) => ({ ...r, bytes: undefined, attemptId: undefined, touched: undefined, touchedBase: undefined, version: (BigInt(r.baseVersion) + 1n).toString(), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })

function sheet(extra: Partial<SingleEditorSaveOptions> = {}) {
  let n = 0, touched: string[] | "unknown" | undefined = []
  const rows: NativeDraft[] = [], states: NativeSaveState[] = [], kept: boolean[] = []
  const journal = { persist: vi.fn(async (d: NativeDraft) => { rows.push(d) }), confirm: vi.fn().mockResolvedValue(undefined), recovery: vi.fn().mockResolvedValue([]), onRetire: vi.fn(() => () => {}), close: vi.fn().mockResolvedValue(undefined), revokeRead: vi.fn().mockResolvedValue(undefined), discardRecovered: vi.fn().mockResolvedValue(undefined) } satisfies NativeDraftJournal
  const engine = { snapshot: vi.fn(async () => { n++; return { bytes: new Uint8Array([0x50, 0x4b, 3, 4, n]), editorRevision: `doc:${n}`, format: "xlsx" as const, ...(touched !== undefined ? { touched } : {}) } }) }
  const transport = { save: vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r)), reconcile: vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r)) }
  const controller = createSingleEditorSave({ workspaceId: "w", pageId: "p", applicationId: "gridcraft", format: "xlsx", enginePin: "engine-pin", generation: "1", sessionId: "tab", baseVersion: "2", journal, engine, transport, idleMs: 10_000, onState: s => { states.push(s) }, onKept: k => { kept.push(k) }, ...extra })
  return { controller, journal, engine, transport, rows, states, kept, last: () => states.at(-1), set touched(v: string[] | "unknown" | undefined) { touched = v } }
}

describe("a Sheet opened on a kept draft (D11)", () => {
  it("names the draft's cells with its first save, keeps them with the draft, and drops them after the receipt", async () => {
    const r = sheet({ carried: { touched: ["'L'!B2"], base: "2" } })
    // Restored: the editor itself has changed nothing yet.
    await r.controller.save()
    const first = r.transport.save.mock.calls[0][0]
    expect(first.touched).toEqual(["'L'!B2"])
    expect(first.touchedBase).toBeUndefined()
    expect(r.rows[0].touched, "the journal row keeps the cells too").toEqual(["'L'!B2"])
    expect(r.last()).toEqual({ phase: "saved", dirty: false })
    // After the receipt the editor's checkpoint is that capture: only what it names now.
    r.touched = ["'L'!C3"]
    r.controller.edited("doc:9")
    await r.controller.save()
    expect(r.transport.save.mock.calls[1][0].touched).toEqual(["'L'!C3"])
    await r.controller.close()
  })

  it("over a newer version counts them from the draft's own version, also in a draft kept again", async () => {
    const r = sheet({ carried: { touched: ["'L'!B2"], base: "1" } })
    r.touched = ["'L'!D4"]
    r.transport.save.mockRejectedValueOnce(new TypeError("Failed to fetch"))
    r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("absent"))
    await r.controller.save().catch(() => {})
    const first = r.transport.save.mock.calls[0][0]
    expect(first.baseVersion).toBe("2")
    expect(first.touchedBase).toBe("1")
    expect(first.touched).toEqual(["'L'!B2", "'L'!D4"])
    // The row kept for a later Restore says the same.
    expect(r.rows[0]).toMatchObject({ baseVersion: "2", touchedBase: "1", touched: ["'L'!B2", "'L'!D4"] })
    await r.controller.close()
  })

  it("a draft or an editor that named no cells is saved as unknown, never as an empty list", async () => {
    const r = sheet({ carried: { touched: ["'L'!B2"], base: "2" } })
    r.touched = undefined
    await r.controller.save()
    expect(r.transport.save.mock.calls[0][0].touched).toBe("unknown")
    await r.controller.close()
  })
})

describe("an edit no save carries soon is kept in this browser (D12)", () => {
  it("offline: written to the journal at once and after each edit, nothing sent, and only then kept", async () => {
    vi.useFakeTimers()
    const r = sheet()
    r.controller.setOffline(true)
    r.controller.edited("doc:1")
    expect(r.kept.at(-1), "an edit not yet in the journal is not kept").toBe(false)
    await vi.advanceTimersByTimeAsync(LOCAL_CAPTURE_MS - 50)
    expect(r.journal.persist).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(100)
    expect(r.journal.persist).toHaveBeenCalledOnce()
    expect(r.transport.save).not.toHaveBeenCalled()
    expect(r.kept.at(-1)).toBe(true)
    r.controller.edited("doc:2")
    expect(r.kept.at(-1)).toBe(false)
    await vi.advanceTimersByTimeAsync(LOCAL_CAPTURE_MS + 50)
    expect(r.journal.persist).toHaveBeenCalledTimes(2)
    expect(r.kept.at(-1)).toBe(true)
    await r.controller.close()
  })

  it("going offline with an unsaved edit writes it at once", async () => {
    vi.useFakeTimers()
    const r = sheet()
    r.controller.edited("doc:1")
    await vi.advanceTimersByTimeAsync(LOCAL_CAPTURE_MS * 3)
    expect(r.journal.persist, "online, the autosave keeps it").not.toHaveBeenCalled()
    r.controller.setOffline(true)
    await vi.advanceTimersByTimeAsync(1)
    expect(r.journal.persist).toHaveBeenCalledOnce()
    expect(r.kept.at(-1)).toBe(true)
    await r.controller.close()
  })

  it("a storage failure leaves it not kept", async () => {
    vi.useFakeTimers()
    const r = sheet()
    r.journal.persist.mockRejectedValue(new Error("quota"))
    r.controller.setOffline(true)
    r.controller.edited("doc:1")
    await vi.advanceTimersByTimeAsync(LOCAL_CAPTURE_MS + 50)
    expect(r.kept.at(-1)).toBe(false)
    await r.controller.close()
  })

  it("an edit during a save still on its way is kept without waiting for that save (D13: still saving)", async () => {
    vi.useFakeTimers()
    const r = sheet(), answer = deferred<unknown>()
    let request: NativeSaveRequest | undefined
    r.transport.save.mockImplementationOnce(async req => { request = req; return answer.promise })
    r.controller.edited("doc:1")
    await vi.advanceTimersByTimeAsync(10_000)
    await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
    expect(r.last()?.phase).toBe("saving")
    r.controller.edited("doc:5")
    expect(r.last()?.phase, "the upload is still running").toBe("saving")
    await vi.advanceTimersByTimeAsync(LOCAL_CAPTURE_MS + 50)
    expect(r.journal.persist).toHaveBeenCalledTimes(2)
    expect(r.kept.at(-1)).toBe(true)
    // The autosave of the newer edit comes due while the first save is still on its way: still saving.
    await vi.advanceTimersByTimeAsync(10_000)
    expect(r.states.filter(s => s.phase === "draft")).toEqual([])
    expect(r.last()?.phase).toBe("saving")
    answer.resolve(receipt(request!))
    await vi.advanceTimersByTimeAsync(10_050)
    await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledTimes(2))
    await vi.waitFor(() => expect(r.last()).toEqual({ phase: "saved", dirty: false }))
    await r.controller.close()
  })
})

it("a fidelity refusal carries the parts the server named to the host", async () => {
  const r = sheet()
  const parts = [{ code: "worksheet", count: 1, part: "worksheet", element: "worksheet", check: "outside_edit_scope" }]
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("fidelity_loss", parts))
  await r.controller.save()
  expect(r.last()).toEqual({ phase: "draft", dirty: true, reason: "fidelity_loss", parts })
  await r.controller.close()
})
