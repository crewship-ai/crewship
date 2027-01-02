// @vitest-environment node
import { existsSync } from "node:fs"
import { buildSync } from "esbuild"
import { chromium } from "@playwright/test"
import { installLocalDraftKeyFixture } from "../local-draft-seal.test-support"
import { expect, it } from "vitest"

it.skipIf(!existsSync(chromium.executablePath()))("roundtrips a 5 MiB native recovery through real Chromium IndexedDB and excludes another tab", async () => {
  const browser = await chromium.launch({ headless: true })
  try {
    const context = await browser.newContext()
    await context.route("http://localhost/**", route => route.fulfill({ body: "<!doctype html><title>Native recovery journal</title>", contentType: "text/html" }))
    const a = await context.newPage(), b = await context.newPage()
    const code = buildSync({ entryPoints: [`${process.cwd()}/lib/mooring/native-draft.ts`], bundle: true, write: false, format: "iife", globalName: "nativeDraft", platform: "browser" }).outputFiles[0].text
    for (const page of [a, b]) { await installLocalDraftKeyFixture(page, {human: () => "alice"}); await page.goto("http://localhost/native-recovery"); await page.addScriptTag({ content: code }) }
    await a.evaluate(async () => {
      const api = (window as unknown as { nativeDraft: typeof import("./native-draft") }).nativeDraft
      const journal = await api.openNativeDraftJournal({ human: "alice", workspace: "w", page: "p", applicationId: "wordcraft" })
      const bytes = new Uint8Array(5 * 1024 * 1024).fill(73); bytes[0] = 0; bytes[1] = 255; bytes[bytes.length - 1] = 41
      await journal.persist({ applicationId: "wordcraft", enginePin: "fixture-engine", sessionId: "original-tab", generation: "7", baseVersion: "12", editorRevision: "doc:123:0", bytes })
      ;(window as unknown as { journal: typeof journal }).journal = journal
    })
    const refused = await b.evaluate(async () => {
      const api = (window as unknown as { nativeDraft: typeof import("./native-draft") }).nativeDraft
      try { await api.openNativeDraftJournal({ human: "alice", workspace: "w", page: "p", applicationId: "wordcraft" }); return false } catch { return true }
    })
    expect(refused).toBe(true)
    await a.evaluate(async () => (window as unknown as { journal: import("./native-draft").NativeDraftJournal }).journal.close())
    const result = await b.evaluate(async () => {
      const api = (window as unknown as { nativeDraft: typeof import("./native-draft") }).nativeDraft
      const scope = { human: "alice", workspace: "w", page: "p", applicationId: "wordcraft" }
      const journal = await api.openNativeDraftJournal(scope)
      const recovered = await journal.recovery()
      const draft = recovered[0].draft
      const expected = new Uint8Array(5 * 1024 * 1024).fill(73); expected[0] = 0; expected[1] = 255; expected[expected.length - 1] = 41
      const digest = async (bytes: Uint8Array) => Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256", new Uint8Array(bytes)))).join(",")
      const same = await digest(expected) === await digest(draft.bytes)
      await journal.confirm(draft) // this mount cannot clear an orphan via an unrelated ACK
      const retained = (await journal.recovery()).length
      await journal.revokeRead()
      const empty = await api.openNativeDraftJournal(scope)
      const purged = (await empty.recovery()).length
      await empty.close()
      return { same, retained, purged, actions: recovered[0].actions, pin: draft.enginePin, generation: draft.generation, baseVersion: draft.baseVersion, editorRevision: draft.editorRevision, sessionId: draft.sessionId }
    })
    expect(result).toEqual({ same: true, retained: 1, purged: 0, actions: ["compare", "copy"], pin: "fixture-engine", generation: "7", baseVersion: "12", editorRevision: "doc:123:0", sessionId: "original-tab" })
  } finally { await browser.close() }
})

it.skipIf(!existsSync(chromium.executablePath()))("proves only the very copy that is stored, in the browser's own storage", async () => {
  const browser = await chromium.launch({ headless: true })
  try {
    const context = await browser.newContext()
    await context.route("http://localhost/**", route => route.fulfill({ body: "<!doctype html><title>Native recovery journal</title>", contentType: "text/html" }))
    const page = await context.newPage()
    const code = buildSync({ entryPoints: [`${process.cwd()}/lib/mooring/native-draft.ts`], bundle: true, write: false, format: "iife", globalName: "nativeDraft", platform: "browser" }).outputFiles[0].text
    await installLocalDraftKeyFixture(page, { human: () => "alice" }); await page.goto("http://localhost/native-proof"); await page.addScriptTag({ content: code })
    const seen = await page.evaluate(async () => {
      const api = (window as unknown as { nativeDraft: typeof import("./native-draft") }).nativeDraft
      const file = (n: number) => ({ applicationId: "gridcraft", enginePin: "e", sessionId: "s", generation: "1", baseVersion: "2", editorRevision: `doc:${n}`, format: "xlsx" as const, bytes: new Uint8Array([0x50, 0x4b, 3, 4, n]) })
      // Every step in a journal of its own page; what the next opening finds is what a person is offered.
      const left = async (name: string, steps: (journal: Awaited<ReturnType<typeof api.openNativeDraftJournal>>) => Promise<void>) => {
        const scope = { human: "alice", workspace: "w", page: name, applicationId: "gridcraft" }
        const first = await api.openNativeDraftJournal(scope)
        await steps(first); await first.close()
        const rows = await api.peekNativeRecovery(scope)
        const next = await api.openNativeDraftJournal(scope), bytes = rows[0] && (await next.readRecovery!(rows[0])).bytes
        await next.close()
        return rows.map(row => ({ revision: row.draft.editorRevision, proven: row.proven ?? null, at: row.savedAt, last: bytes?.at(-1) }))
      }
      return {
        written: await left("a", async j => { await j.persist(file(1), undefined, 1000) }),
        proven: await left("b", async j => { const copy = await j.persist(file(1), undefined, 1000) as string; if (!await j.prove!(copy)) throw Error("not proven") }),
        disproven: await left("c", async j => { const copy = await j.persist(file(1), undefined, 1000) as string; await j.prove!(copy); await j.disprove!(copy) }),
        late: await left("d", async j => { const copy = await j.persist(file(1), undefined, 1000) as string; await j.persist(file(2), undefined, 2000); if (await j.prove!(copy)) throw Error("proved another copy") }),
        lateDisproof: await left("e", async j => { const a = await j.persist(file(1), undefined, 1000) as string, b = await j.persist(file(2), undefined, 2000) as string; await j.prove!(b); await j.disprove!(a) }),
        removed: await left("f", async j => { const copy = await j.persist(file(1), undefined, 1000) as string; await j.confirm(file(1)); if (await j.prove!(copy)) throw Error("brought back a removed copy") }),
        outdated: await left("g", async j => { const copy = await j.persist(file(1), undefined, 1000) as string; if (await j.prove!(copy, () => false)) throw Error("proved an outdated copy") }),
        saidIncomplete: await left("h", async j => { const copy = await j.persist({ ...file(1), incomplete: true }, undefined, 1000) as string; await j.prove!(copy) }),
      }
    })
    const windows = await page.evaluate(async () => {
      const api = (window as unknown as { nativeDraft: typeof import("./native-draft") }).nativeDraft
      const file = (n: number) => ({ applicationId: "gridcraft", enginePin: "e", sessionId: `s${n}`, generation: "1", baseVersion: "2", editorRevision: `doc:${n}`, format: "xlsx" as const, bytes: new Uint8Array([0x50, 0x4b, 3, 4, n]) })
      const scope = { human: "alice", workspace: "w", page: "two", applicationId: "gridcraft" }
      const one = await api.openNativeDraftJournal(scope)
      const a = await one.persist(file(1), undefined, 1000) as string
      await one.prove!(a)
      // Only one window at a time keeps copies of a document. The next one has a row of its own.
      const refused = await api.openNativeDraftJournal(scope).then(() => false, () => true)
      await one.close()
      const two = await api.openNativeDraftJournal(scope), b = await two.persist(file(2), undefined, 2000) as string
      const crossed = await two.prove!(a)
      await two.prove!(b); await two.disprove!(a); await two.disprove!(b)
      await two.close()
      const rows = await api.peekNativeRecovery(scope)
      return { refused, crossed, rows: rows.map(row => ({ revision: row.draft.editorRevision, proven: row.proven ?? null, at: row.savedAt })).sort((x, y) => x.at! - y.at!) }
    })
    expect(windows).toEqual({ refused: true, crossed: false, rows: [{ revision: "doc:1", proven: true, at: 1000 }, { revision: "doc:2", proven: false, at: 2000 }] })
    const row = { revision: "doc:1", proven: null, at: 1000, last: 1 }
    expect(seen).toEqual({
      written: [row], proven: [{ ...row, proven: true }], disproven: [{ ...row, proven: false }], late: [{ revision: "doc:2", proven: null, at: 2000, last: 2 }],
      lateDisproof: [{ revision: "doc:2", proven: true, at: 2000, last: 2 }], removed: [], outdated: [row], saidIncomplete: [row],
    })
  } finally { await browser.close() }
}, 60_000)
