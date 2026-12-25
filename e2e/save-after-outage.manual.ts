/**
 * OUTAGE_TEST=1 pnpm exec playwright test -c playwright.save-after-outage.config.ts
 * Supply PLAYWRIGHT_BASE_URL, OUTAGE_WORKSPACE_ID, OUTAGE_EMAIL, OUTAGE_PASSWORD,
 * TEST_EXPECTED_ORIGIN, TEST_EXPECTED_WORKSPACE_SLUG and TEST_LEDGER_DIR.
 * For interrupted runs see fixtures/test-page-ledger.ts. OUTAGE_SCRATCHPAD is optional. Use one test owner on a disposable workspace.
 * Word and Sheet use the native save coordinator. File-editor fallback and
 * the chat workbook's separate read-only offline policy are outside this test.
 */
import { test as base, expect, type BrowserContext, type Page } from "@playwright/test"
import { mkdir, writeFile } from "node:fs/promises"
import { loginStorageState } from "./acceptance/prd/auth"
import { APPLICATIONS, NativePage, type NativeApplication } from "./acceptance/prd/craft-lease/native"
import { initializeNative, testContent } from "./fixtures/native-test-content"
import { acquire, frameOf, typeMarker, VIEWPORT, workbookResponse } from "./acceptance/prd/outage-lostack/native"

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

  doc: async ({ profile, application }, provide, info) => {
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
  },
})

for (const { application, label } of APPLICATIONS) {
  test.describe(label, () => {
    test.use({ application })
    for (const mode of modes) {
      test(mode, async ({ profile, doc }, info) => {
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
        page.on("response", response => {
          if (response.request().method() !== "POST") return
          const path = decodeURIComponent(new URL(response.url()).pathname)
          if (path === savePath || path === documentPath + "/reconcile") {
            record(path === savePath ? "save" : "reconcile", response.status())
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
          await expect.poll(async () => (await read()).values).toEqual(markers.slice(0, 1))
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

          // Give automatic recovery a chance, then permit only one visible action.
          let clicked = false
          const returned = performance.now()
          await expect.poll(async () => {
            const head = await read()
            if (!clicked && head.version === baseline.version && performance.now() - returned > 2000) {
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
