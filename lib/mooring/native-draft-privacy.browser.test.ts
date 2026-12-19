// @vitest-environment node
import { existsSync } from "node:fs"
import { buildSync } from "esbuild"
import { chromium, type Page } from "@playwright/test"
import { installLocalDraftKeyFixture } from "../local-draft-seal.test-support"
import { expect, it } from "vitest"

const scope = { human: "alice", workspace: "w", page: "p", applicationId: "wordcraft" }
const fixture = { applicationId: "wordcraft", enginePin: "fixture", sessionId: "tab", generation: "1", baseVersion: "1", editorRevision: "opaque" }
type Journal = import("./native-draft").NativeDraftJournal
type NativeWindow = Window & { nativeDraft: typeof import("./native-draft"); legacyDraft: typeof import("../document-queue"); journal?: Journal; opening?: Promise<string>; status?: string; releasePurge?: () => void; purging?: boolean; revoking?: Promise<void> }
async function withBrowser(run: (a: Page, b: Page) => Promise<void>) {
  expect(existsSync(chromium.executablePath())).toBe(true)
  const browser = await chromium.launch({ headless: true })
  try {
    const context = await browser.newContext()
    await context.route("http://localhost/**", route => route.fulfill({ body: "<!doctype html><title>Native privacy barrier</title>", contentType: "text/html" }))
    const native = buildSync({ entryPoints: [`${process.cwd()}/lib/mooring/native-draft.ts`], bundle: true, write: false, format: "iife", globalName: "nativeDraft", platform: "browser" }).outputFiles[0].text
    const legacy = buildSync({ entryPoints: [`${process.cwd()}/lib/document-queue.ts`], bundle: true, write: false, format: "iife", globalName: "legacyDraft", platform: "browser" }).outputFiles[0].text
    const a = await context.newPage(), b = await context.newPage()
    for (const page of [a, b]) { await installLocalDraftKeyFixture(page, {human: () => "alice"}); await page.goto("http://localhost/privacy"); await page.addScriptTag({ content: native }); await page.addScriptTag({ content: legacy }) }
    await run(a, b)
  } finally { await browser.close() }
}
it("fails native storage closed without Web Locks while preserving the legacy fallback", () => withBrowser(async a => {
  const result = await a.evaluate(async ({ scope, fixture }) => {
    const w = window as unknown as NativeWindow
    Object.defineProperty(navigator, "locks", { configurable: true, value: undefined })
    let first: Journal | undefined, peer: Journal | undefined, peerLateWrite = false
    try { first = await w.nativeDraft.openNativeDraftJournal(scope) } catch { /* Native-only fail closed. */ }
    try { peer = await w.nativeDraft.openNativeDraftJournal(scope) } catch { /* Native-only fail closed. */ }
    const nativeRefused = first === undefined && peer === undefined
    if (first && peer) {
      await first.persist({ ...fixture, bytes: new Uint8Array([1]) })
      await peer.persist({ ...fixture, bytes: new Uint8Array([2]) })
      await first.revokeRead()
      try { await peer.persist({ ...fixture, bytes: new Uint8Array([9]) }); peerLateWrite = true } catch { /* Retired producer. */ }
    }
    await first?.close(); await peer?.close()
    const legacy = await w.legacyDraft.openDocumentDrafts("alice", "w", "legacy")
    await legacy.put({ id: "legacy", schema: 1, epoch: "legacy", update: "", attempted: true, snapshot: "legacy fallback" })
    const legacyWorks = (await legacy.load()).length === 1
    legacy.close()
    return { nativeRefused, peerLateWrite, legacyWorks }
  }, { scope, fixture })
  expect(result).toEqual({ nativeRefused: true, peerLateWrite: false, legacyWorks: true })
}))
it("rejects old queued native openers and holds the Page lock throughout privacy purge", () => withBrowser(async (a, b) => {
  await a.evaluate(async scope => { const w = window as unknown as NativeWindow; w.journal = await w.nativeDraft.openNativeDraftJournal(scope) }, scope)
  await b.evaluate(scope => {
    const w = window as unknown as NativeWindow
    w.status = "pending"
    w.opening = w.nativeDraft.openNativeDraftJournal(scope).then(journal => { w.journal = journal; return w.status = "opened" }, () => w.status = "refused")
  }, scope)
  await expect.poll(() => b.evaluate(async () => (window as unknown as NativeWindow).status === "refused" || (await navigator.locks.query()).pending!.length > 0)).toBe(true)
  await a.evaluate(() => {
    const w = window as unknown as NativeWindow, original = indexedDB.open.bind(indexedDB)
    indexedDB.open = (...args: Parameters<IDBFactory["open"]>) => {
      const request = original(...args)
      Object.defineProperty(request, "onsuccess", { set(callback: (event: Event) => void) {
        request.addEventListener("success", event => { w.purging = true; w.releasePurge = () => callback.call(request, event) }, { once: true })
      } })
      return request
    }
    w.revoking = w.journal!.revokeRead()
  })
  await a.waitForFunction(() => (window as unknown as NativeWindow).purging)
  const beforeRelease = await b.evaluate(async scope => {
    const w = window as unknown as NativeWindow
    const first = await w.opening
    let duringRefused = false
    if (first === "refused") {
      try { w.journal = await w.nativeDraft.openNativeDraftJournal(scope) } catch { duringRefused = true }
    }
    return { first, duringRefused }
  }, scope)
  await a.evaluate(async () => { const w = window as unknown as NativeWindow; w.releasePurge!(); await w.revoking })
  const lateWrite = await b.evaluate(async fixture => {
    const w = window as unknown as NativeWindow
    if (!w.journal) return false
    try { await w.journal.persist({ ...fixture, bytes: new Uint8Array([9]) }); return true } catch { return false } finally { await w.journal.close() }
  }, fixture)
  expect({ ...beforeRelease, lateWrite }).toEqual({ first: "refused", duringRefused: true, lateWrite: false })
}))
it("rejects read revocation from a closed lifecycle and preserves a fresh authorized mount", () => withBrowser(async (a, b) => {
  await a.evaluate(async scope => { const w = window as unknown as NativeWindow; w.journal = await w.nativeDraft.openNativeDraftJournal(scope); await w.journal.close() }, scope)
  await b.evaluate(async ({ scope, fixture }) => { const w = window as unknown as NativeWindow; w.journal = await w.nativeDraft.openNativeDraftJournal(scope); await w.journal.persist({ ...fixture, bytes: new Uint8Array([7]) }) }, { scope, fixture })
  const retiredRejected = await a.evaluate(async () => { try { await (window as unknown as NativeWindow).journal!.revokeRead(); return false } catch { return true } })
  const bytes = await b.evaluate(async scope => {
    const w = window as unknown as NativeWindow; await w.journal!.close()
    const observer = await w.nativeDraft.openNativeDraftJournal(scope)
    const bytes = (await observer.recovery()).map(row => Array.from(row.draft.bytes)); await observer.close(); return bytes
  }, scope)
  expect({ retiredRejected, bytes }).toEqual({ retiredRejected: true, bytes: [[7]] })
}))

it("recovers an encrypted workbook over 80 MiB and retains it on a stale acknowledgement", () => withBrowser(async a => {
  const result = await a.evaluate(async ({ scope, fixture }) => {
    const w = window as unknown as NativeWindow
    const sheet = { ...scope, applicationId: "gridcraft" }
    const journal = await w.nativeDraft.openNativeDraftJournal(sheet)
    const bytes = new Uint8Array(80 * 1024 * 1024 + 1)
    bytes.set([80, 75, 3, 4])
    bytes[bytes.length - 1] = 123
    const draft = { ...fixture, applicationId: sheet.applicationId, bytes, format: "xlsx" as const, touched: ["A1"] }
    await journal.persist(draft)
    bytes[bytes.length - 1] = 44
    await journal.confirm(draft)
    await journal.close()
    const raw = await w.legacyDraft.openDocumentDrafts(sheet.human, sheet.workspace, sheet.page)
    const [row] = await raw.load()
    raw.close()
    await navigator.locks.request(`crewship-document-drafts:${JSON.stringify([sheet.human, sheet.workspace, sheet.page])}`, () => {})
    const reopened = await w.nativeDraft.openNativeDraftJournal(sheet)
    const [entry] = await reopened.recoveryIndex!()
    const recovered = await reopened.readRecovery!(entry)
    await reopened.close()
    return { sealed: JSON.parse(row.snapshot).format, encryptedSize: row.workbook?.size, size: recovered.bytes.length, last: recovered.bytes.at(-1), touched: recovered.touched }
  }, { scope, fixture })
  expect(result).toMatchObject({ sealed: "crewship-local-draft-v1", size: 80 * 1024 * 1024 + 1, last: 123, touched: ["A1"] })
  expect(result.encryptedSize).toBeGreaterThan(result.size)
}), 60_000)

it("lists and discards conflict archives without decrypting workbook contents", () => withBrowser(async a => {
  const result = await a.evaluate(async ({ scope, fixture }) => {
    const w = window as unknown as NativeWindow
    const sheet = { ...scope, applicationId: "gridcraft" }
    const writer = await w.nativeDraft.openNativeDraftJournal(sheet)
    const bytes = new Uint8Array(1024 * 1024)
    let target: string | undefined
    for (let i = 1; i <= 6; i++) {
      bytes.set([80, 75, i])
      const entry = await writer.archiveConflict!({ ...fixture, applicationId: sheet.applicationId, bytes, format: "xlsx" }, [{ sheet: "Data", a1: "B2" }])
      if (i === 3) target = entry.source?.id
      if ("bytes" in entry.draft) throw Error("Archive retained plaintext")
    }
    await writer.close()
    const decrypt = crypto.subtle.decrypt.bind(crypto.subtle)
    let loads = 0, manifests = 0
    crypto.subtle.decrypt = (algorithm, key, data) => {
      if (data.byteLength > bytes.length) loads++
      else manifests++
      return decrypt(algorithm, key, data)
    }
    const journal = await w.nativeDraft.openNativeDraftJournal(sheet)
    const entries = await journal.recoveryIndex!()
    const listed = loads
    const chosen = entries.find(entry => entry.source?.id === target)!
    manifests = 0
    const selected = await journal.readRecovery!(chosen)
    await journal.discardRecovered(chosen)
    const accessed = manifests
    const remaining = await journal.recoveryIndex!()
    const stale = await journal.readRecovery!(chosen).then(() => false, () => true)
    await journal.close()
    const retired = await journal.readRecovery!(remaining[0]).then(() => false, () => true)
    return {
      count: entries.length, deferred: entries.every(entry => !("bytes" in entry.draft)), listed, loads, accessed,
      selected: selected.bytes[2], remaining: remaining.length, stale, retired,
    }
  }, { scope, fixture })
  expect(result).toEqual({ count: 6, deferred: true, listed: 0, loads: 1, accessed: 2, selected: 3, remaining: 5, stale: true, retired: true })
}), 30_000)
