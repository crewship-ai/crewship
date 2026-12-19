// Run only on a disposable installation with a writable crew. Creates unique
// files and Sheets and leaves them for inspection until the instance is reset.
// Set PLAYWRIGHT_BASE_URL, CRAFT_QA_CREW (slug), E2E_EMAIL and E2E_PASSWORD.
// CRAFT_QA_PYTHON must have openpyxl. Run the default 80 MiB policy first:
// pnpm exec playwright test -c e2e/craft-native/large.config.ts
// Repeat with CRAFT_QA_ABOVE_LIMIT=1 after raising the upload limit to >=81 MiB.
import { execFileSync } from "node:child_process"
import { createHash, randomUUID } from "node:crypto"
import { createReadStream, statSync } from "node:fs"
import { fileURLToPath } from "node:url"
import { expect, test, type Frame, type Page } from "@playwright/test"
import { loginStorageState } from "../acceptance/prd/auth"
import { lockButton } from "../acceptance/prd/craft-session/frame"
import * as native from "../acceptance/prd/outage-lostack/native"

function required(key: string) {
  const value = process.env[key]
  if (!value) throw new Error(`Missing ${key}`)
  return value
}

function workbook(path: string, ...args: string[]) {
  return execFileSync(required("CRAFT_QA_PYTHON"), [fileURLToPath(new URL("./large_workbook.py", import.meta.url)), path, ...args], {
    encoding: "utf8", env: { PATH: process.env.PATH, NODE_ENV: "test" },
  }).trim()
}

async function digest(path: string) {
  const hash = createHash("sha256")
  for await (const chunk of createReadStream(path)) hash.update(chunk)
  return hash.digest("hex")
}

async function checkCell(frame: Frame, expected: string) {
  await expect.poll(() => frame.evaluate(async () => {
    const grid = (window as Window & {
      gridcraft?: { execute(id: string, params: { cell: string }): Promise<{ text?: string; input?: string }> }
    }).gridcraft
    if (!grid) throw new Error("GridCraft did not expose its workbook reader")
    const cell = await grid.execute("cell.get", { cell: "Stock!B2" })
    return cell.text ?? cell.input
  })).toBe(expected)
}

async function download(page: Page, name: RegExp, path: string) {
  await page.getByTestId("craft-status-bar").getByRole("button", { name: "More", exact: true }).click()
  const pending = page.waitForEvent("download")
  await page.getByRole("menuitem", { name }).click()
  await (await pending).saveAs(path)
}

const raised = process.env.CRAFT_QA_ABOVE_LIMIT === "1"
for (const mib of raised ? [81] : [16, 80, 81]) {
  const refused = !raised && mib === 81
  test(`Files → GridCraft ${mib} MiB ${refused ? "visible refusal" : "edit and reopen"}`, async ({ browser }, info) => {
    const origin = required("PLAYWRIGHT_BASE_URL")
    const crew = required("CRAFT_QA_CREW")
    const account = { email: required("E2E_EMAIL"), password: required("E2E_PASSWORD") }
    const login = async () => browser.newPage({
      baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT,
    })
    const filename = `inventory-${randomUUID()}.xlsx`
    const source = info.outputPath(filename)
    const counts = workbook(source, "--mib", String(mib))
    expect(statSync(source).size).toBe(mib * 2 ** 20)
    let start = Date.now()
    const log = (step: string, detail = "") => {
      console.log(`${mib} MiB ${step} ${Date.now() - start} ms ${detail}`)
      start = Date.now()
    }
    const page = await login()
    const marker = "Checked" + randomUUID().slice(0, 8)
    let editorURL: string
    try {
      await page.goto(`/crews?crew=${encodeURIComponent(crew)}&tab=files`)
      const files = page.getByTestId("crew-files")
      await expect(files.getByRole("button", { name: "Upload", exact: true })).toBeEnabled()
      const writes: string[] = []
      let uploadType: string | undefined
      page.on("request", request => {
        const path = new URL(request.url()).pathname
        if (request.method() === "POST" && /\/(pages|workbooks|craft\/initialize|craft\/lease\/release)$/.test(path)) {
          writes.push(decodeURIComponent(path))
          if (path.endsWith("/craft/initialize")) uploadType = request.headers()["content-type"]
        }
      })
      log("ready", `${statSync(source).size} bytes, last rows ${counts}`)
      await files.getByTestId("crew-files-picker").setInputFiles(source)
      const row = files.getByTestId("crew-files-list").getByText(filename, { exact: true })
      if (refused) {
        const status = files.getByTestId("crew-files-status")
        await expect(status).toHaveAttribute("data-state", "failed")
        await expect(status).toContainText(filename)
        await expect(status).toContainText(/80 MiB/)
        await expect(row).toHaveCount(0)
        expect(writes).toEqual([])
        log("refused before page creation")
        return
      }
      await row.click()
      const open = files.getByRole("button", { name: "Open in GridCraft" })
      await expect(open).toBeEnabled()
      log("uploaded")
      // Files imports into an empty personal Page. The offline workbook
      // endpoint is absent on installations with only the native editor.
      const [created] = await Promise.all([
        page.waitForResponse(r => r.request().method() === "POST" && /^\/api\/v1\/(pages|workbooks)$/.test(new URL(r.url()).pathname)),
        open.click(),
      ])
      const creation = new URL(created.url())
      expect(creation.pathname).toBe("/api/v1/pages")
      expect(created.status()).toBe(201)
      expect(created.request().postDataJSON().allow_empty).toBe(true)
      const { id } = await created.json()
      expect(id).toBeTruthy()
      await page.waitForURL(/\/pages\/craft\/editor\?.*page_id=/)
      editorURL = page.url()
      const params = new URL(editorURL).searchParams
      expect(params.get("page_id")).toBe(id)
      expect(params.get("workspace_id")).toBe(creation.searchParams.get("workspace_id"))
      expect(uploadType).toBe("application/octet-stream")
      const craft = `/api/v1/pages/@${id}/craft`
      expect(writes).toEqual(["/api/v1/pages", `${craft}/initialize`, `${craft}/lease/release`])
      await expect(await lockButton(page, "Edit")).toBeEnabled()
      const frame = await native.acquire(page, "gridcraft")
      await checkCell(frame, "Pending")
      log("opened for editing")
      await native.typeMarker(page, frame, "gridcraft", marker, "B2")
      await checkCell(frame, marker)
      log("edited")
      expect(await native.waitSaved(page, 180_000, "1")).toBe("2")
      log("saved version 2")
      await native.release(page)
    } finally {
      await page.close()
    }

    const fresh = await login()
    try {
      await fresh.goto(editorURL)
      await expect(await lockButton(fresh, "Edit")).toBeEnabled()
      await checkCell(await native.frameOf(fresh, "gridcraft"), marker)
      log("reopened in a new session")
      const original = info.outputPath("original.xlsx")
      await download(fresh, /^Download the original/, original)
      expect(await digest(original)).toBe(await digest(source))
      log("original unchanged")
      const saved = info.outputPath("saved.xlsx")
      await download(fresh, /^Download as \.xlsx/, saved)
      workbook(saved, "--counts", counts, "--marker", marker)
      log("verified all saved cells", `${statSync(saved).size} bytes`)
    } finally {
      await fresh.close()
    }
  })
}
