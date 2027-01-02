// The scenario is in shared-document.ts. The person fills in the form of the sample PDF; the
// agent adds a note and fills in a field.
import { randomUUID } from "node:crypto"
import { readFileSync } from "node:fs"
import { expect, type Page } from "@playwright/test"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, expectSaved, openChat, read, write } from "./agent-run"
import { restoreFromHistory } from "./version-history"
import { createDocument, holdSaves, marker, SAVE_MS, sharedEditingTest, signedIn, stored } from "./shared-document"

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
    host, bar, status,
    handover: host.getByTestId("craft-agent-handover"),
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
      // Move past Cancel to Extract before confirming.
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

// Only a catalog with PDF can run this. shared-editing-catalog.spec.ts logs when it has none.
const catalog = process.env.CRAFT_GATE_CATALOG
const hasPDF = catalog ? readFileSync(catalog, "utf8").split(",").some((pin) => pin.trim().startsWith("pdfcraft=")) : false

if (hasPDF) sharedEditingTest("pdfcraft", "PDF", 0, async ({ api, agent, sidecar, browser }) => {
  // 0: in a chat of its own, the agent makes a PDF for the person and writes into it.
  const making = await openChat(api, agent)
  let run = await sidecar.run(api, making, "Make a new PDF with a note.")
  const name = `shared-editing-made-${randomUUID().slice(0, 8)}`
  const made = await run.tool("create", { app: "pdf", name, request_id: randomUUID() })
  expect(made, `the agent creates a PDF: ${JSON.stringify(made.refusal ?? made.status)}`).toMatchObject({ http: 201, status: "created", app: "pdfcraft", name, version: 1 })
  const madeId = made.page_id!
  expect((await run.tool("documents")).documents, "the agent may write into it").toMatchObject([{ page_id: madeId, app: "pdfcraft", version: 1, write: true }])
  const opening = marker("agent")
  const written = expectSaved(await write(run, "comment_add", { page: 1, type: "note", at: [240, 320], contents: opening, author: agent.name }, "1", madeId), "1")
  await run.finish()
  const madeRef = { pageId: madeId, workspaceId: process.env.CRAFT_GATE_WORKSPACE ?? "", initVersion: "1" }
  const readable = await stored(api, madeRef, "pdfcraft")
  expect(readable.version).toBe(written)
  expect((await content(readable.raw)).notes, "the person reads what the agent wrote").toEqual([opening])

  const chat = await openChat(api, agent)
  const ref = await createDocument(api, "pdfcraft", chat, readFileSync(new URL("../../public/craft-samples/form.pdf", import.meta.url)))
  const head = () => stored(api, ref, "pdfcraft")
  const original = await head()
  const page = await (await signedIn(browser)).newPage()
  await page.goto(N.editorURL(ref))
  const pdf = editor(page)
  await pdf.ready(ref.initVersion)
  let loads = 0
  page.on("load", () => { loads++ })
  const personSaves = async (field: keyof typeof FIELDS, text: string, value: string, after: string) => {
    await pdf.type(field, text)
    await pdf.save()
    const saved = await head()
    expect(BigInt(saved.version), "the person's save adds a version").toBeGreaterThan(BigInt(after))
    expect((await content(saved.raw)).fields[field], "the person's text is saved").toBe(value)
    return saved.version
  }

  const first = marker("person")
  let version = await personSaves("name", first, first, ref.initVersion)

  // The person takes a page out of the saved document. It is downloaded; the document stays as it was.
  const saved = await head()
  const page1 = await pdf.extractPage()
  expect(page1.name).toMatch(/ \(page 1\)\.pdf$/)
  expect(await content(page1.raw), "the file holds the one page with the person's text").toMatchObject({ pages: 1, fields: { name: first } })
  await pdf.ready(version)
  const untouched = await head()
  expect(untouched.version, "taking a page out adds no version").toBe(version)
  expect(untouched.raw.equals(saved.raw), "the saved document stays as it was").toBe(true)

  // 1: the person holds the document with nothing unsaved. The editor hands it over and takes the agent's version.
  const note = marker("agent")
  run = await sidecar.run(api, chat, "Add a note to the form.", { allowEdits: { pageId: ref.pageId, version } })
  expect((await run.tool("documents")).documents, "the run's document").toMatchObject([{ page_id: ref.pageId, app: "pdfcraft", write: true }])
  version = expectSaved(await write(run, "comment_add", { page: 1, type: "note", at: [240, 320], contents: note, author: agent.name }, version), version)
  const withAgent = await head()
  expect(withAgent.version).toBe(version)
  expect(await content(withAgent.raw), "the agent's version keeps the person's text").toMatchObject({ fields: { name: first }, notes: [note] })
  await pdf.ready(version)
  await run.finish()

  // 2: the person saves, the agent reads it and changes that very text.
  const second = marker("person")
  version = await personSaves("city", second, second, version)
  run = await sidecar.run(api, chat, "Mark the city as checked.", { allowEdits: { pageId: ref.pageId, version } })
  const answer = await read(run, "form_fields")
  expect(answer, "the agent reads the saved version").toMatchObject({ http: 200, status: "read", version: Number(version) })
  const seen = JSON.stringify(answer.result).match(new RegExp(second))?.[0]
  expect(seen, "the agent reads what the person just saved").toBeTruthy()
  version = expectSaved(await write(run, "form_fill", { values: { city: `${seen} checked` } }, version), version)
  expect(await content((await head()).raw)).toMatchObject({ fields: { name: first, city: `${second} checked` }, notes: [note] })
  await pdf.ready(version)

  // The agent goes on in the same run, without waiting for the editor. A clean editor lets every write
  // through and then belongs to the person again: point 3 starts with their next change.
  for (const state of ["read", "compared", "checked twice"]) {
    version = expectSaved(await write(run, "form_fill", { values: { city: `${seen} ${state}` } }, version), version)
  }
  expect(await content((await head()).raw)).toMatchObject({ fields: { name: first, city: `${second} checked twice` }, notes: [note] })
  await pdf.ready(version)
  expect(loads, "the open editor took the agent's versions without a reload").toBe(0)

  // 3: the person has an unsaved change. The agent waits, is refused, and nothing of the person's is lost.
  const third = marker("person")
  const saves = await holdSaves(page)
  await pdf.type("name", ` ${third}`)
  const waiting = write(run, "form_fill", { values: { name: "agent took this" } }, version)
  await expect(pdf.handover, "the person is asked").toContainText(`${agent.name} wants to edit`, { timeout: 15_000 })
  await pdf.handover.getByRole("button", { name: "Keep editing", exact: true }).click()
  const refused = await waiting
  expectRefused(refused, "holder_human")
  expect(refused.refusal?.detail, "the agent learns the person was asked").toMatchObject({ asked: true })
  expect((await head()).version, "nothing was written").toBe(version)
  await expect(pdf.handover, "the question goes away with the agent's request").toBeHidden({ timeout: 30_000 })
  await expect(pdf.status, "the person's change is still open").toHaveText("Unsaved changes · save in the app")
  await saves.release()
  await pdf.save()
  const kept = await head()
  expect(BigInt(kept.version)).toBeGreaterThan(BigInt(version))
  const both = { fields: { name: `${first} ${third}`, city: `${second} checked twice` }, notes: [note] }
  expect(await content(kept.raw), "the person's text is saved after the refusal").toMatchObject(both)

  // 3: with that saved, a write from the version the agent read before is refused as well.
  expectRefused(await write(run, "form_fill", { values: { name: "agent took this" } }, version), "version_moved")
  const unmoved = await head()
  expect(unmoved.version, "nothing was written").toBe(kept.version)
  expect(unmoved.raw.equals(kept.raw), "the person's saved file stays as it was").toBe(true)
  await run.finish()

  // 4: the same document, open beside the chat, without "Allow agent edits".
  run = await sidecar.run(api, chat, "What does the form say?", { open: { pageId: ref.pageId, version: kept.version } })
  expect((await run.tool("documents")).documents).toMatchObject([{ page_id: ref.pageId, write: false }])
  const allowed = await read(run, "form_fields")
  expect(allowed.status, "reading stays possible").toBe("read")
  expect(JSON.stringify(allowed.result)).toContain(third)
  expectRefused(await write(run, "form_fill", { values: { city: "agent without permission" } }, kept.version), "refused_by_consent")
  expectRefused(await run.forged("call", { tool: "form_fields", params: {} }), "not_bound")
  expect((await head()).version, "nothing was written").toBe(kept.version)
  await run.finish()
  await pdf.stop()
  await page.context().close()

  // 5
  const again = await (await signedIn(browser)).newPage()
  await again.goto(N.editorURL(ref))
  const reopened = editor(again)
  await reopened.ready(kept.version)
  expect(await content((await head()).raw), "the reopened document holds the work of both").toMatchObject(both)
  const restored = await restoreFromHistory(api, again, ref, "pdf", original)
  await reopened.ready(restored.version)
  await reopened.stop()
  await again.context().close()

  // 5: the restored document opens once more and takes the next save.
  const lastPage = await (await signedIn(browser)).newPage()
  await lastPage.goto(N.editorURL(ref))
  const afterRestore = editor(lastPage)
  await afterRestore.ready(restored.version)
  expect((await head()).raw.equals(original.raw), "opening it changed nothing").toBe(true)
  const fourth = marker("person")
  await afterRestore.type("name", fourth)
  await afterRestore.save()
  const next = await head()
  expect(BigInt(next.version), "the save adds a version").toBeGreaterThan(BigInt(restored.version))
  const start = await content(original.raw)
  expect(await content(next.raw), "version 1 and the new text").toEqual({ ...start, fields: { ...start.fields, name: fourth } })
  await afterRestore.stop()
  await lastPage.context().close()
})
