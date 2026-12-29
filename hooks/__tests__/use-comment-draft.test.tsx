// One comment draft in two tabs: each tab has its own module and hook, both share the browser's storage.
import { act, cleanup, renderHook, type RenderHookResult } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { CommentDraft } from "../use-comment-draft"

vi.mock("@/lib/local-draft-seal", () => ({
  createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
  forgetLocalDraftPage() {}, isSealedLocalDraft: (value: string) => value !== "legacy plaintext", LocalDraftReadRevoked: class extends Error {},
}))

type Row = [string, string, string, string]
type Tab = RenderHookResult<CommentDraft, unknown>
const disk = new Map<string, { text: string; revision?: string }>()
let broken = false
const at = (row: Row) => JSON.stringify(row)
const works = () => { if (broken) throw new Error("storage is off") }
/** Like IndexedDB: a removal names the revision it is about. */
const storage = {
  get: async (row: Row) => { works(); return disk.get(at(row))?.text },
  read: async (row: Row) => { works(); return disk.get(at(row)) },
  put: async (row: Row, text: string, revision?: string) => { disk.set(at(row), { text, revision }) },
  delete: async (row: Row) => { disk.delete(at(row)) },
  purge: async () => { disk.clear() },
  capture: async () => [],
  removeCaptured: async (rows: { row: Row; revision: string | null }[]) => { for (const { row, revision } of rows) if (disk.get(at(row))?.revision === revision) disk.delete(at(row)) },
}
const ROW: Row = ["me", "artifact-viewer-comment", "ws", "page"], KEY = at(ROW)
const settled = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

async function openTab(): Promise<Tab> {
  vi.resetModules()
  const drafts = await import("@/lib/artifact-drafts")
  drafts.setArtifactDraftStore(storage)
  const { useCommentDraft } = await import("../use-comment-draft")
  const tab = renderHook(() => useCommentDraft(KEY, true))
  await settled()
  return tab
}
const type = (tab: Tab, text: string) => act(async () => { await tab.result.current.change(text) })
async function accepted(tab: Tab, sent: ReturnType<CommentDraft["submitted"]>) {
  let emptied = false
  await act(async () => { const done = tab.result.current.settle(sent!); emptied = done.emptied; await done.stored })
  return emptied
}

beforeEach(() => { vi.useFakeTimers(); disk.clear(); broken = false })
afterEach(() => { cleanup(); vi.useRealTimers() })

it("sending in one tab keeps the same text that the other tab stored after it", async () => {
  const one = await openTab()
  await type(one, "Same words")
  const two = await openTab()
  expect(two.result.current.text).toBe("Same words")
  const sent = one.result.current.submitted()
  await type(two, "Same words!"); await type(two, "Same words")
  const theirs = disk.get(KEY)
  expect(await accepted(one, sent)).toBe(true)
  expect(one.result.current.text).toBe("")
  // Equal words, another revision: it is the other tab's draft.
  expect(disk.get(KEY)).toEqual(theirs)
  expect(two.result.current.text).toBe("Same words")
})

it("a late answer to a sent comment removes neither newer text here nor the other tab's", async () => {
  const one = await openTab()
  await type(one, "First")
  const sent = one.result.current.submitted()
  await type(one, "First and more")
  expect(await accepted(one, sent)).toBe(false)
  expect(one.result.current.text).toBe("First and more")
  expect(disk.get(KEY)?.text).toBe("First and more")

  const again = one.result.current.submitted()
  const two = await openTab()
  await type(two, "From the other tab")
  await accepted(one, again)
  expect(disk.get(KEY)?.text).toBe("From the other tab")
})

it("a late answer removes the sent draft when nothing newer was written", async () => {
  const one = await openTab()
  await type(one, "Sent")
  const sent = one.result.current.submitted()
  expect(await accepted(one, sent)).toBe(true)
  expect(disk.size).toBe(0)
})

it("sending text written without storage leaves the draft of the other tab alone", async () => {
  const two = await openTab()
  await type(two, "Same words")
  const theirs = disk.get(KEY)
  broken = true
  const one = await openTab()
  await settled(31_000)
  expect(one.result.current.status).toBe("failed")
  act(() => one.result.current.writeWithoutSaving())
  await type(one, "Same words")
  broken = false
  const sent = one.result.current.submitted()
  expect(await accepted(one, sent)).toBe(true)
  expect(one.result.current).toMatchObject({ text: "", status: "unsaved", ready: true })
  expect(disk.get(KEY)).toEqual(theirs)
  expect(two.result.current.text).toBe("Same words")
})

it("two tabs writing at once are not merged: the last write is what stays", async () => {
  const one = await openTab(), two = await openTab()
  await type(one, "From the first tab"); await type(two, "From the second tab")
  expect(one.result.current.text).toBe("From the first tab")
  expect(disk.get(KEY)?.text).toBe("From the second tab")
  expect((await openTab()).result.current.text).toBe("From the second tab")
})

it("offers a plaintext copy without saving over it when migration is unavailable", async () => {
  const name = "artifact-viewer-comment:me:ws:page"
  vi.mocked(localStorage.getItem).mockImplementation(key => key === name ? "legacy plaintext" : null)
  try {
    const tab = await openTab()
    expect(tab.result.current.text).toBe("legacy plaintext")
    expect(tab.result.current.status).toBe("unsaved")
    await type(tab, "my edit")
    await accepted(tab, tab.result.current.submitted())
    expect(disk.size).toBe(0)
    expect(localStorage.removeItem).not.toHaveBeenCalledWith(name)
  } finally { vi.mocked(localStorage.getItem).mockReturnValue(null) }
})

it.each([false, true])("recovers both stores after a failed write and reload (same words: %s)", async same => {
  const local = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation(key => local.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { local.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation(key => { local.delete(key) })
  const put = vi.spyOn(storage, "put")
  try {
    const first = await openTab()
    await type(first, "Database draft")
    put.mockRejectedValueOnce(new Error("quota"))
    const fallback = same ? "Database draft" : "Later local draft"
    await type(first, fallback)
    first.unmount()
    const before = [new Map(local), new Map(disk)]
    expect(local.size).toBe(1)
    expect(disk.size).toBe(1)
    const tab = await openTab()
    if (same) {
      expect(tab.result.current.copies).toBeUndefined()
    } else {
      expect(tab.result.current.copies).toEqual({ local: fallback, database: "Database draft" })
      expect(tab.result.current.ready).toBe(false)
      act(() => tab.result.current.choose("local"))
    }
    expect(tab.result.current).toMatchObject({ status: "unsaved", text: fallback })
    await type(tab, "Changed before sending")
    expect(await accepted(tab, tab.result.current.submitted())).toBe(true)
    expect([local, disk]).toEqual(before)
    expect(put).toHaveBeenCalledTimes(2)
  } finally {
    put.mockRestore()
    vi.mocked(localStorage.getItem).mockReturnValue(null)
    vi.mocked(localStorage.setItem).mockReset()
    vi.mocked(localStorage.removeItem).mockReset()
  }
})
