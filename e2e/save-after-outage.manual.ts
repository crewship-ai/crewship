/**
 * OUTAGE_TEST=1 pnpm exec playwright test -c playwright.save-after-outage.config.ts
 * Supply PLAYWRIGHT_BASE_URL, OUTAGE_WORKSPACE_ID, OUTAGE_EMAIL, OUTAGE_PASSWORD,
 * TEST_EXPECTED_ORIGIN, TEST_EXPECTED_WORKSPACE_SLUG and TEST_LEDGER_DIR.
 * For interrupted runs see fixtures/test-page-ledger.ts. OUTAGE_SCRATCHPAD is optional. Use one test owner on a disposable workspace.
 * Word and Sheet use the native save coordinator. File editors use explicit Save.
 * The chat workbook's separate read-only offline policy is outside this test.
 */
import { test as base, expect, type BrowserContext, type Page } from "@playwright/test"
import { mkdir, readFile, writeFile } from "node:fs/promises"
import { inflateSync } from "node:zlib"
import { unzipSync } from "fflate"
import { loginStorageState } from "./acceptance/prd/auth"
import { APPLICATIONS, NativePage, type NativeApplication } from "./acceptance/prd/craft-lease/native"
import { initializeNative, testContent } from "./fixtures/native-test-content"
import { acquire, editorURL, frameOf, readDocument, sha256, typeMarker, VIEWPORT, workbookResponse } from "./acceptance/prd/outage-lostack/native"

import { cleanupTrackedPage, createTrackedPage, required, target } from "./fixtures/test-page-ledger"

const markers = ["TESTbefore", "TESTduring", "TESTlater"]
const modes = ["offline", "503", "close-offline", "close-503"] as const
const status = (page: Page) => page.locator("button[data-status]:visible, [data-slot=craft-status-text]:visible")

const test = base.extend<{ doc: NativePage; application: NativeApplication }, { profile: BrowserContext }>({
  application: ["wordcraft", { option: true }],
  profile: [async ({ browser }, provide) => {
    if (required("OUTAGE_TEST") !== "1") throw new Error("Explicit test opt-in required")
    const { origin } = target("outage")
    const storageState = await loginStorageState(origin, {
      email: required("OUTAGE_EMAIL"), password: required("OUTAGE_PASSWORD"),
    })
    const profile = await browser.newContext({ baseURL: origin, storageState, viewport: VIEWPORT, serviceWorkers: "block" })
    try {
      await provide(profile)
    } finally {
      await profile.close()
    }
  }, { scope: "worker" }],

  doc: [async ({ profile, application }, provide, info) => {
    await mkdir(info.outputDir, { recursive: true })
    console.log("Evidence", info.outputDir)
    const { id, file } = await createTrackedPage(profile.request, "outage")
    try {
      const doc = new NativePage(required("OUTAGE_WORKSPACE_ID"), id, application)
      await initializeNative(profile.request, doc)
      await provide(doc)
    } finally {
      try {
        for (const page of profile.pages()) await page.close()
      } finally {
        await profile.setOffline(false)
        await cleanupTrackedPage(profile.request, file)
      }
    }
  }, { timeout: 210_000 }],
})

for (const { application, label } of APPLICATIONS) {
  test.describe(label, () => {
    test.use({ application })
    for (const mode of modes) {
      test(mode, async ({ profile, doc }, info) => {
        test.setTimeout(105_000)
        const close = mode.startsWith("close")
        const offline = mode.endsWith("offline")
        const started = performance.now()
        const events: { ms: number; event: string; detail?: unknown }[] = []
        const record = (event: string, detail?: unknown) => events.push({ ms: Math.round(performance.now() - started), event, detail })
        let page = await profile.newPage()
        const shot = async (stage: string) => {
          record(stage, await status(page).allInnerTexts())
          await page.screenshot({ path: info.outputPath(stage + ".png"), timeout: 3000 })
        }
        const api = profile.request
        const observer = await doc.session(api)
        const read = async () => {
          const head = await doc.document(api, observer)
          return { version: head.version, values: await testContent(page, application, Buffer.from(head.bytes, "base64")) }
        }
        const documentPath = "/api/v1/pages/@" + doc.pageId + "/craft/document"
        const savePath = documentPath + "/save"
        let preparing = false
        page.on("response", async response => {
          if (response.request().method() !== "POST") return
          const path = decodeURIComponent(new URL(response.url()).pathname)
          if (path === savePath || path === documentPath + "/reconcile") {
            record(path === savePath ? "save" : "reconcile", response.status())
            if (response.status() === 503 && path === savePath) {
              const body = await response.json().catch(() => null)
              if (body?.code === "craft_engine_preparing") preparing = true
            }
          }
        })
        let failing = false
        let failures = 0
        let verified = false
        const savedStatus = () => status(page).filter({ hasText: /^(Editing · )?saved\b/i }).first()
        try {
          await page.goto(doc.editorPath)
          const frame = await acquire(page, application)
          await typeMarker(page, frame, application, markers[0], "A1")
          // A workbook can initialize without running its validator. Its first write is the readiness check.
          await expect.poll(async () => {
            if (preparing) throw new Error(application + " engine is still preparing before the outage test")
            return (await read()).values
          }, { timeout: 60_000 }).toEqual(markers.slice(0, 1))
          await expect(savedStatus()).toBeVisible()
          const baseline = await read()
          record("baseline", baseline)
          if (offline) {
            await profile.setOffline(true)
            expect(await page.evaluate(() => navigator.onLine)).toBe(false)
          } else {
            await page.route(url => decodeURIComponent(url.pathname) === savePath, async route => {
              if (!failing || route.request().method() !== "POST") return route.continue()
              await route.fulfill({ status: 503, json: { error: "TEST temporary outage" } })
              failures++
              record("503")
            })
            failing = true
          }
          record("outage")
          await typeMarker(page, frame, application, markers[1], "A2")
          if (!offline) await expect.poll(() => failures).toBeGreaterThan(0)
          await typeMarker(page, frame, application, markers[2], "A3")
          const warning = /not saved|not confirmed|kept in this browser|unsaved/i
          await expect(status(page).filter({ hasText: warning }).first()).toBeVisible()
          await expect(savedStatus()).toHaveCount(0)
          await shot("unsaved")
          // APIRequestContext is independent of the browser's emulated offline network.
          expect(await read()).toEqual(baseline)

          if (close) {
            let warned = false
            page.on("dialog", async dialog => {
              warned = dialog.type() === "beforeunload"
              await dialog.accept()
            })
            const closed = page.waitForEvent("close", { timeout: 5000 })
            await page.close({ runBeforeUnload: true })
            await closed
            record("window closed", { warned })
          }
          failing = false
          if (offline) await profile.setOffline(false)
          record("connection restored")

          if (close) {
            page = await profile.newPage()
            await page.goto(doc.editorPath)
            const compare = page.getByText(/^Local draft · version/).locator("..").getByRole("button", { name: "Compare", exact: true })
            await expect(compare.first()).toBeVisible()
            await shot("reopened")
            await compare.first().click()
            await expect(page.getByRole("button", { name: "Close comparison" })).toBeVisible()
            await shot("comparison")
            const draft = page.locator('textarea[aria-label="Local draft"]')
            let bytes: Buffer
            if (await draft.isVisible()) {
              bytes = Buffer.from(await draft.inputValue())
            } else {
              // The workbook comparison displays hashes. Read the actual local copy.
              const copy = page.getByText(/^Local draft · version/).first().locator("..").getByRole("button", { name: "Keep a copy" })
              const [download] = await Promise.all([page.waitForEvent("download"), copy.click()])
              const parts: Buffer[] = []
              for await (const part of await download.createReadStream()) parts.push(Buffer.from(part))
              bytes = Buffer.concat(parts)
            }
            expect(await testContent(page, application, bytes)).toEqual(markers)
            expect(await read()).toEqual(baseline)
            verified = true
            record("complete local draft, server unchanged")
            return
          }

          // Word must recover without a click. Sheet may offer one explicit retry.
          let clicked = false
          const returned = performance.now()
          await expect.poll(async () => {
            const head = await read()
            if (application === "gridcraft" && !clicked && head.version === baseline.version && performance.now() - returned > 2000) {
              const retry = page.getByRole("button", { name: /^(Check the result|Save again|Restore my changes|Edit)$/ }).first()
              if (await retry.isVisible() && await retry.isEnabled()) {
                clicked = true
                record("one click", await retry.innerText())
                await retry.click()
              }
            }
            return head.values
          }, { timeout: 15000 }).toEqual(markers)
          await expect(savedStatus()).toBeVisible()
          const saved = await read()
          expect(saved.values).toEqual(markers)
          record("saved", { ...saved, clicked })
          await shot("saved")
          const loaded = page.waitForResponse(response => {
            const path = decodeURIComponent(new URL(response.url()).pathname)
            return response.request().method() === "GET" && path === documentPath && response.status() === 200
          })
          const [response] = await Promise.all([loaded, page.reload()])
          const binary = response.headers()["content-type"]?.startsWith("application/octet-stream")
          const reopened = binary ? await workbookResponse(response) : await response.json()
          const bytes = binary ? Buffer.from(reopened.bytes) : Buffer.from(reopened.bytes, "base64")
          await frameOf(page, application)
          expect(await testContent(page, application, bytes)).toEqual(markers)
          await shot("reloaded")
          const fresh = await doc.document(api, await doc.session(api))
          expect(await testContent(page, application, Buffer.from(fresh.bytes, "base64"))).toEqual(markers)
          expect(fresh.version).toBe(saved.version)
          verified = true
          record("verified", fresh.version)
        } finally {
          if (!page.isClosed() && !verified) {
            await shot("failure").catch(() => {})
          }
          await writeFile(info.outputPath("events.json"), JSON.stringify(events, null, 2))
        }
      })
    }
  })
}

const files = [
  ["pdfcraft", "pdf", "form.pdf"],
  ["cadcraft", "dxf", "apartment.dxf"],
  ["figcraft", "figcraft", "glass-and-vectors.figcraft"],
] as const

for (const [app, format, sample] of files) {
  for (const duringSave of [true, false]) {
    test(app + (duringSave ? " interrupted save" : " unsaved edit"), async ({ profile }, info) => {
      test.setTimeout(120_000)
      const api = profile.request
      const workspaceId = required("OUTAGE_WORKSPACE_ID")
      const page = await profile.newPage()
      const { id, file } = await createTrackedPage(api, "outage")
      const craft = "/api/v1/pages/@" + id + "/craft/"
      const query = "?" + new URLSearchParams({ workspace_id: workspaceId })
      const shot = async (stage: string) => page.screenshot({ path: info.outputPath(stage + ".png"), timeout: 5000 })
      console.log("Evidence", info.outputDir)
      try {
        const original = await readFile("public/craft-samples/" + sample)
        const init = await api.post(craft + "initialize" + query, {
          data: { application_id: app, bytes: original.toString("base64") },
        })
        expect(init.status(), "initialize " + app).toBe(201)
        const { session_token, generation, version } = await init.json()
        const release = await api.post(craft + "lease/release" + query, {
          headers: { "X-Craft-Session": session_token }, data: { generation },
        })
        expect(release.status()).toBe(200)
        const ref = { workspaceId, pageId: id, initVersion: version }
        await page.goto(editorURL(ref))
        const host = page.getByTestId("file-craft-editor")
        const bar = host.getByRole("status").first()
        await expect(bar).toHaveText(/^Editing/, { timeout: 45_000 })
        const canvas = host.frameLocator("iframe").locator("canvas")
        const paint = () => canvas.evaluate(() => new Promise<void>(resolve =>
          requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
        const ready = async () => {
          await expect(canvas).toBeVisible()
          await expect(page.getByTestId("opening-surface")).toBeHidden({ timeout: 20_000 })
          await paint()
        }
        await ready()
        await shot("opened")
        if (app === "pdfcraft") {
          // The name field of form.pdf at the fixed test viewport.
          await canvas.click({ position: { x: 200, y: 250 } })
          await page.keyboard.type("TESTdraft", { delay: 65 })
          await page.keyboard.press("Tab")
        } else if (app === "cadcraft") {
          await canvas.click({ position: { x: 530, y: 420 } })
          // Keep the line visible below the bedroom label after reopening. The second point is relative.
          for (const command of ["line", "8500,1000", "2000,1800"]) {
            await page.keyboard.type(command, { delay: 45 })
            await page.keyboard.press("Enter")
          }
          await page.keyboard.press("Escape")
        } else if (app === "figcraft") {
          await canvas.click({ position: { x: 530, y: 420 } })
          await paint()
          await page.keyboard.press("r")
          await paint()
          const box = await canvas.boundingBox()
          if (!box) throw Error("FigCraft canvas disappeared")
          const x = box.x + box.width / 2 - 140
          const y = box.y + box.height / 2 - 60
          await page.mouse.move(x, y)
          await page.mouse.down()
          await page.mouse.move(x + 110, y + 120, { steps: 10 })
          await page.mouse.up()
        }
        await expect(bar).toHaveText(/Unsaved changes/)
        const read = () => readDocument(api, ref, format)
        const unchanged = async () => {
          const head = await read()
          expect(head.version).toBe(String(version))
          expect(sha256(head.raw)).toBe(sha256(original))
        }
        if (duringSave) {
          let interrupted = false
          await page.route(url => decodeURIComponent(url.pathname) === craft + "document/save", async route => {
            await profile.setOffline(true)
            await route.abort("internetdisconnected")
            interrupted = true
          }, { times: 1 })
          await page.keyboard.press("ControlOrMeta+s")
          await expect.poll(() => interrupted).toBe(true)
          await expect(bar).toHaveText(/Checking the save/)
        } else {
          await profile.setOffline(true)
          await page.waitForFunction(() => !navigator.onLine)
          await expect(bar).toHaveText(/Unsaved changes/)
        }
        expect(await page.evaluate(() => navigator.onLine)).toBe(false)
        await unchanged()
        await expect(bar).toHaveText(duringSave ? /Checking the save/ : /Unsaved changes/)
        await shot("offline")
        await profile.setOffline(false)
        if (!duringSave) await page.keyboard.press("ControlOrMeta+s")
        await expect(bar).toHaveText("Saved", { timeout: 35_000 })
        const saved = await read()
        expect(BigInt(saved.version)).toBe(BigInt(version) + 1n)
        expect(sha256(saved.raw)).not.toBe(sha256(original))
        if (app === "pdfcraft") {
          // PdfCraft writes the sample form field into a compressed object stream.
          const pdf = saved.raw.toString("latin1")
          const streams = [...pdf.matchAll(/\/ObjStm[^\r\n]*\/FlateDecode[^\r\n]*\r?\nstream\r?\n([\s\S]*?)endstream/g)]
          const content = streams.map(([, data]) =>
            inflateSync(Buffer.from(data, "latin1"), { maxOutputLength: 1 << 20 }).toString("latin1"))
          expect(content.some(text => /\/V\s*\(TESTdraft\)/.test(text))).toBe(true)
        } else if (app === "figcraft") {
          const rectangles = (data: Buffer) => {
            const nodes: Record<string, { type: string; width: number; height: number }> =
              JSON.parse(Buffer.from(unzipSync(data)["document.json"]).toString()).nodes
            return Object.values(nodes).filter(n => n.type === "rectangle" && n.width > 0 && n.height > 0)
          }
          expect(rectangles(saved.raw)).toHaveLength(rectangles(original).length + 1)
        } else {
          const lines = saved.raw.toString("ascii").split(/\r?\n\s*0\r?\nLINE\r?\n/)
          expect(lines.slice(1).filter(line => {
            const values = line.trim().split(/\r?\n/).map(x => x.trim())
            const fields = new Map<string, number>()
            for (let i = 0; i < values.length && values[i] !== "0"; i += 2) fields.set(values[i], Number(values[i + 1]))
            return ["10", "20", "11", "21"].map(key => fields.get(key)).join(",") === "8500,1000,10500,2800"
          })).toHaveLength(1)
        }
        await shot("saved")
        const loading = page.waitForResponse(r => r.request().method() === "GET" &&
          decodeURIComponent(new URL(r.url()).pathname) === craft + "document" && r.status() === 200)
        const [response] = await Promise.all([loading, page.reload()])
        const reopened = await response.json()
        expect(String(reopened.version)).toBe(saved.version)
        expect(sha256(Buffer.from(reopened.bytes, "base64"))).toBe(sha256(saved.raw))
        await expect(bar).toHaveText(/^Editing|^View only/, { timeout: 45_000 })
        await ready()
        await shot("reopened")
      } catch (error) {
        await shot("failure").catch(() => {})
        throw error
      } finally {
        try {
          await profile.setOffline(false)
          await page.close()
        } finally {
          await cleanupTrackedPage(api, file)
        }
      }
    })
  }
}
