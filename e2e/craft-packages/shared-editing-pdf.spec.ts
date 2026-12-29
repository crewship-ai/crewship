import { randomUUID } from "node:crypto"
import { readFileSync } from "node:fs"
import { expect, test, type Page } from "@playwright/test"
import * as N from "../acceptance/prd/outage-lostack/native"
import { loginStorageState } from "../acceptance/prd/auth"
import { enableHistory, restoreFromHistory } from "./version-history"

const SAVE_MS = 45_000
const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }

const OPEN_MS = 60_000
// Points of the sample page (300 x 400), from its bottom left corner.
const PAGE = { width: 300, height: 400 }
const FIELDS = { name: { x: 150, y: 361, right: 276 }, city: { x: 150, y: 190, right: 276 } }
const EMPTY = { x: 60, y: 60 }

/** The page count of a PDF and what its first page holds, read by another PDF reader than the one under test. */
async function content(raw: Buffer): Promise<{ pages: number; fields: Record<string, unknown>; notes: string[] }> {
  const { getDocument } = await import("pdfjs-dist/legacy/build/pdf.mjs")
  const task = getDocument({ data: new Uint8Array(raw), verbosity: 0 })
  try {
    const file = await task.promise
    const found = await (await file.getPage(1)).getAnnotations()
    return {
      pages: file.numPages,
      fields: Object.fromEntries(found.filter((a) => a.subtype === "Widget").map((a) => [a.fieldName, a.fieldValue])),
      notes: found.filter((a) => a.subtype === "Text").map((a) => String(a.contentsObj?.str ?? "")),
    }
  } finally {
    await task.destroy()
  }
}

/** The open PDF editor as the person uses it. It draws on a canvas, so the page is found on a screenshot. */
function editor(page: Page) {
  const host = page.getByTestId("file-craft-editor")
  const bar = host.getByTestId("craft-status-bar")
  const status = bar.getByRole("status")
  const canvas = host.frameLocator("iframe").locator("canvas")
  type Box = { x: number; y: number; width: number; height: number }

  /** The white sheet of paper on the canvas, whole, or null while it is not there. */
  const paper = async (): Promise<Box | null> => {
    const png = (await canvas.screenshot({ animations: "disabled" })).toString("base64")
    return page.evaluate(async ([data, ratio]) => {
      const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), (c) => c.charCodeAt(0))], { type: "image/png" }))
      const { width: w, height: h } = image
      const draw = new OffscreenCanvas(w, h).getContext("2d")!
      draw.drawImage(image, 0, 0)
      const px = draw.getImageData(0, 0, w, h).data
      const white = new Uint8Array(w * h)
      for (let i = 0; i < white.length; i++) white[i] = Math.min(px[4 * i], px[4 * i + 1], px[4 * i + 2]) >= 252 ? 1 : 0
      let best: { x: number; y: number; width: number; height: number } | null = null
      for (let start = 0; start < white.length; start++) {
        if (!white[start]) continue
        white[start] = 0
        const stack = [start]
        let left = w, right = 0, top = h, bottom = 0
        while (stack.length) {
          const at = stack.pop()!, x = at % w, y = (at - x) / w
          left = Math.min(left, x); right = Math.max(right, x); top = Math.min(top, y); bottom = Math.max(bottom, y)
          for (const next of [x > 0 ? at - 1 : -1, x < w - 1 ? at + 1 : -1, at - w, at + w]) {
            if (next >= 0 && next < white.length && white[next]) { white[next] = 0; stack.push(next) }
          }
        }
        const width = right - left + 1, height = bottom - top + 1
        if (width > 200 && Math.abs(width / height - ratio) < 0.02 && width > (best?.width ?? 0)) best = { x: left, y: top, width, height }
      }
      return best
    }, [png, PAGE.width / PAGE.height] as const)
  }

  /** Waits until the whole page stands still, zooming out to it when it does not fit. */
  const settled = async (): Promise<Box> => {
    let box: Box | null = null, before: string | undefined
    await expect.poll(async () => {
      box = await paper()
      if (!box) {
        await canvas.focus()
        await page.keyboard.press("ControlOrMeta+0")
      }
      const now = JSON.stringify(box), still = box !== null && now === before
      before = now
      return still
    }, { timeout: OPEN_MS, message: "the editor shows the whole page of the PDF" }).toBe(true)
    return box!
  }
  const position = (box: Box, point: { x: number; y: number }) => ({
    x: box.x + (point.x * box.width) / PAGE.width,
    y: box.y + ((PAGE.height - point.y) * box.height) / PAGE.height,
  })

  /** An opened text field is filled light yellow, unlike the white page and the blue mark of a closed one. */
  const typing = async (at: { x: number; y: number }): Promise<boolean> => {
    const png = (await canvas.screenshot({ animations: "disabled" })).toString("base64")
    const [r, g, b] = await page.evaluate(async ([data, x, y]) => {
      const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), (c) => c.charCodeAt(0))], { type: "image/png" }))
      const draw = new OffscreenCanvas(image.width, image.height).getContext("2d")!
      draw.drawImage(image, 0, 0)
      return [...draw.getImageData(Math.round(x), Math.round(y), 1, 1).data]
    }, [png, at.x, at.y] as const)
    return r >= 250 && g >= 250 && b >= 235 && b < 250
  }

  const shot = async () => (await canvas.screenshot({ animations: "disabled" })).toString("base64")
  /** The share of the canvas that differs between two screenshots. */
  const difference = (one: string, other: string) => page.evaluate(async (shots) => {
    const [a, b] = await Promise.all(shots.map(async (data) => {
      const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), (c) => c.charCodeAt(0))], { type: "image/png" }))
      const draw = new OffscreenCanvas(image.width, image.height).getContext("2d")!
      draw.drawImage(image, 0, 0)
      return draw.getImageData(0, 0, image.width, image.height).data
    }))
    if (a.length !== b.length) return 1
    let differ = 0
    for (let i = 0; i < a.length; i += 4) {
      if (Math.max(Math.abs(a[i] - b[i]), Math.abs(a[i + 1] - b[i + 1]), Math.abs(a[i + 2] - b[i + 2])) > 16) differ++
    }
    return differ / (a.length / 4)
  }, [one, other])
  /** Waits until the canvas shows something else than `before` and stands still. A blinking caret does not count. */
  const next = async (before: string, what: string): Promise<string> => {
    let last = before
    await expect.poll(async () => {
      const now = await shot()
      const there = await difference(before, now) > 0.002 && await difference(last, now) < 0.0005
      last = now
      return there
    }, { timeout: 15_000, message: what }).toBe(true)
    return last
  }
  /** Presses a key and lets the editor draw, so that the next key meets its result. */
  const press = async (key: string) => {
    await page.keyboard.press(key)
    await canvas.evaluate(() => new Promise<void>((done) => {
      let frames = 4
      const step = () => { if (--frames) requestAnimationFrame(step); else done() }
      requestAnimationFrame(step)
    }))
  }

  return {
    /** Waits until the person can edit `version` here. */
    ready: async (version: string) => {
      await expect(host, `the open editor shows version ${version}`).toHaveAttribute("data-shown-version", version, { timeout: OPEN_MS })
      await expect(status, "the person can edit").toHaveText(/^(Editing|Saved)/, { timeout: OPEN_MS })
    },
    /** Types at the end of a form field. The change stays in the editor. */
    type: async (field: keyof typeof FIELDS, text: string) => {
      const box = await settled(), { x, y, right } = FIELDS[field]
      await canvas.click({ position: position(box, { x, y }) })
      await expect.poll(() => typing(position(box, { x: right, y })), { timeout: 15_000, message: `the field ${field} is open for typing` }).toBe(true)
      await page.keyboard.press("End")
      await page.keyboard.type(text, { delay: 45 })
      await page.keyboard.press("Enter")
      await expect(status, "the editor reports the change").toHaveText("Unsaved changes · save in the app", { timeout: 15_000 })
    },
    save: async () => {
      // The keys go to the editor only while it has the focus.
      await canvas.click({ position: position(await settled(), EMPTY) })
      await page.keyboard.press("ControlOrMeta+s")
      await expect(status).toHaveText("Saved", { timeout: SAVE_MS })
    },
    /** Takes the shown page out into a file of its own, with the keyboard, and returns the downloaded file. */
    extractPage: async () => {
      await canvas.click({ position: position(await settled(), EMPTY) })
      const before = await shot()
      await page.keyboard.press("ControlOrMeta+k")
      const search = await next(before, "the search for commands opens")
      await page.keyboard.type("page.extract", { delay: 45 })
      const found = await next(search, "the search finds the command")
      await page.keyboard.press("Enter")
      await next(found, "the dialog Extract pages opens")
      // From Pages over File name and "Delete pages after extracting" to "Extract pages as separate files".
      // Enter toggles the focused checkbox too. Tab past Cancel to Extract before confirming.
      for (const key of ["Tab", "Tab", "Tab", "Space", "Tab", "Tab"]) await press(key)
      const [download] = await Promise.all([page.waitForEvent("download", { timeout: 30_000 }), page.keyboard.press("Enter")])
      await expect.poll(async () => difference(before, await shot()), { timeout: 15_000, message: "the dialog is closed and the document is shown as before" }).toBeLessThan(0.01)
      return { name: download.suggestedFilename(), raw: readFileSync(await download.path()) }
    },
    /** Gives the document back, so that somebody else can take it at once. */
    stop: async () => {
      await bar.getByRole("button", { name: "Stop editing", exact: true }).click()
      await expect(status).toHaveText("View only", { timeout: 30_000 })
    },
  }
}

const catalog = process.env.CRAFT_GATE_CATALOG
const hasPDF = catalog && readFileSync(catalog, "utf8").split(",").some(pin => pin.trim().startsWith("pdfcraft="))

if (hasPDF) test("PDF preserves edits across browser sessions, extraction and history restore", async ({ browser }) => {
  // Refreshing one browser session rotates its cookies. Give each context its own login.
  const session = async () => browser.newContext({
    baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT, acceptDownloads: true,
  })
  const owner = await session()
  try {
    const api = owner.request
    await enableHistory(api, WORKSPACE)
    const sample = readFileSync(new URL("../../public/craft-samples/form.pdf", import.meta.url))
    const ref = await N.createNative(api, WORKSPACE, "pdfcraft", "Package gate PDF", sample)
    const head = () => N.readDocument(api, ref, "pdf")
    const original = await head()
    const name = randomUUID().slice(0, 8)
    const city = randomUUID().slice(0, 8)
    let version = original.version
    for (const step of ["fill", "extend", "restore", "edit again"] as const) {
      const context = await session()
      try {
        const page = await context.newPage()
        await page.goto(N.editorURL(ref))
        const pdf = editor(page)
        await pdf.ready(version)
        if (step === "restore") {
          const restored = await restoreFromHistory(api, page, ref, "pdf", original)
          version = restored.version
          await pdf.ready(version)
        } else {
          const value = step === "fill" ? name : step === "extend" ? city : randomUUID().slice(0, 8)
          await pdf.type(step === "extend" ? "city" : "name", value)
          await pdf.save()
          const saved = await head()
          expect(BigInt(saved.version)).toBeGreaterThan(BigInt(version))
          version = saved.version
          const start = await content(original.raw)
          const changes = step === "extend" ? { name, city } : { name: value }
          expect(await content(saved.raw)).toEqual({ ...start, fields: { ...start.fields, ...changes } })
          if (step === "fill") {
            const file = await pdf.extractPage()
            expect(file.name).toMatch(/ \(page 1\)\.pdf$/)
            expect(await content(file.raw)).toMatchObject({ pages: 1, fields: { name } })
            await pdf.ready(version)
            const untouched = await head()
            expect(untouched.version).toBe(version)
            expect(untouched.raw.equals(saved.raw)).toBe(true)
          }
        }
        await pdf.stop()
      } finally {
        await context.close()
      }
    }
  } finally {
    await owner.close()
  }
})
