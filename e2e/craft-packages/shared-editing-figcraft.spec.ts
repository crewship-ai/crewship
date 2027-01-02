// The scenario is in shared-document.ts. Before it, the agent creates a design of its own.
import { randomInt, randomUUID } from "node:crypto"
import { readFileSync } from "node:fs"
import { expect, type Page } from "@playwright/test"
import { strFromU8, unzipSync } from "fflate"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, expectSaved, openChat, read, write, type AgentRun, type ToolReply } from "./agent-run"
import { restoreFromHistory } from "./version-history"
import { createDocument, expectAgentChange, holdSaves, marker, SAVE_MS, sharedEditingTest, signedIn, stored } from "./shared-document"

interface Layer {
  id: number; type: string; name: string; parent?: number; characters?: string
  width: number; height: number; transform?: number[]
  fills?: { type: string; color?: { r: number; g: number; b: number } }[]
}

/** Every layer of the saved design by id. */
function layers(bytes: Buffer): Map<number, Layer> {
  const { nodes } = JSON.parse(strFromU8(unzipSync(bytes)["document.json"])) as { nodes: Record<string, Layer> }
  return new Map(Object.values(nodes).map((layer) => [layer.id, layer]))
}

const rectangles = (bytes: Buffer) => [...layers(bytes).values()].filter((layer) => layer.type === "rectangle")
/** What must stay the same about a layer nobody changed. An editor may measure text anew. */
const box = ({ parent, width, height, transform }: Layer) => ({ parent, width, height, transform })
const colour = (layer: Layer) => {
  const { r, g, b } = layer.fills![0].color!
  return "#" + [r, g, b].map((part) => Math.round(part * 255).toString(16).padStart(2, "0")).join("").toUpperCase()
}
/** Every layer of `before` is still there with its type, name and text, except the named ones. */
function expectKept(before: Buffer, after: Buffer, except: number[] = []) {
  const now = layers(after)
  const content = (layer?: Layer) => layer && { type: layer.type, name: layer.name, characters: layer.characters }
  for (const [id, layer] of layers(before)) {
    if (!except.includes(id)) expect(content(now.get(id)), `layer ${id} stays`).toEqual(content(layer))
  }
}
/** The one rectangle `after` has and `before` has not. Nothing else was added. */
function addedRectangle(before: Buffer, after: Buffer): Layer {
  const known = layers(before)
  const added = [...layers(after).values()].filter((layer) => !known.has(layer.id))
  expect(added.map((layer) => layer.type), "one new layer, a rectangle").toEqual(["rectangle"])
  return added[0]
}

/** The agent's answer to a read, which must be of the saved version. */
function answered<T>(reply: ToolReply, version: string): T {
  expect(reply, `the agent reads the saved version: ${JSON.stringify(reply.refusal)}`).toMatchObject({ http: 200, status: "read", version: Number(version) })
  return reply.result as T
}
const find = async (run: AgentRun, params: object, version: string, doc?: string) => answered<{ ids: number[] }>(await read(run, "node.find", params, doc), version).ids

/**
 * FigCraft starts on its own home screen and only then shows the design. There the
 * first tab, the house, is lit against the bar.
 */
async function atHome(page: Page): Promise<boolean> {
  const png = (await page.locator('[data-testid="file-craft-editor"] iframe').screenshot({ animations: "disabled" })).toString("base64")
  return page.evaluate(async (data) => {
    const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), (c) => c.charCodeAt(0))], { type: "image/png" }))
    const canvas = new OffscreenCanvas(image.width, image.height), context = canvas.getContext("2d")!
    context.drawImage(image, 0, 0)
    const [tab, bar] = [28, image.width >> 1].map((x) => context.getImageData(x, 8, 1, 1).data)
    return [0, 1, 2].some((channel) => Math.abs(tab[channel] - bar[channel]) > 8)
  }, png)
}

sharedEditingTest("figcraft", "FigCraft", 1, async ({ api, agent, sidecar, browser }) => {
  const sample = readFileSync(new URL("../../public/craft-samples/glass-and-vectors.figcraft", import.meta.url))
  const chat = await openChat(api, agent)
  const ref = await createDocument(api, "figcraft", chat, sample)
  const head = () => stored(api, ref, "figcraft")
  const original = await head()

  // 0: in another chat the agent creates an empty design and draws into it. The person reads the result.
  let run = await sidecar.run(api, await openChat(api, agent), "Create a design with one rectangle.")
  const name = marker("design")
  const created = await run.tool("create", { app: "figcraft", name, request_id: randomUUID() })
  expect(created, `create: ${JSON.stringify(created.refusal)}`).toMatchObject({ http: 201, status: "created", app: "figcraft", name, version: 1 })
  const made = { ...ref, pageId: created.page_id! }
  expect((await run.tool("documents")).documents).toMatchObject([{ page_id: made.pageId, app: "figcraft", version: 1, write: true, source: "created" }])
  const empty = await stored(api, made, "figcraft")
  expect([...layers(empty.raw).values()].map((layer) => layer.type), "the new design is one empty page").toEqual(["page"])
  expect(await find(run, {}, empty.version, made.pageId), "the agent reads an empty page").toEqual([])
  const shape = { type: "rectangle", name: marker("agent"), x: randomInt(10, 100), y: randomInt(10, 100), width: randomInt(100, 200), height: randomInt(100, 200) }
  const madeVersion = expectSaved(await write(run, "node.create", shape, empty.version, made.pageId), empty.version)
  const madeDesign = await stored(api, made, "figcraft")
  expect(madeDesign.version).toBe(madeVersion)
  expect(addedRectangle(empty.raw, madeDesign.raw), "the person reads the agent's rectangle").toMatchObject({ name: shape.name, width: shape.width, height: shape.height })
  await run.finish()

  const editor = (page: Page) => {
    const host = page.getByTestId("file-craft-editor")
    const status = host.getByTestId("craft-status-bar").getByRole("status")
    const canvas = host.frameLocator("iframe").locator("canvas")
    // FigCraft takes input on animation frames.
    const painted = () => canvas.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
    /** The editor shows `version` and the person can draw. */
    const ready = async (version: string) => {
      await expect(host, `the editor shows version ${version}`).toHaveAttribute("data-shown-version", version, { timeout: 60_000 })
      await expect(status, "the person can edit").toHaveText(/^Editing/, { timeout: 60_000 })
      await expect.poll(() => atHome(page), { timeout: 60_000, message: "the design is open, not FigCraft's home screen" }).toBe(false)
    }
    const focus = async () => {
      await painted()
      await canvas.click({ position: { x: 530, y: 420 } })
      await painted()
    }
    /** Draws a rectangle that starts `dx` from the middle of the canvas. */
    const draw = async (dx: number) => {
      await focus()
      await page.keyboard.press("r")
      await painted()
      const area = (await canvas.boundingBox())!
      const x = area.x + area.width / 2 + dx, y = area.y + area.height / 2 - 60
      await page.mouse.move(x, y)
      await page.mouse.down()
      await page.mouse.move(x + 110, y + 120, { steps: 10 })
      await page.mouse.up()
      await expect(status).toHaveText("Unsaved changes · save in the app", { timeout: 15_000 })
    }
    const save = async (after: string) => {
      await page.keyboard.press("ControlOrMeta+s")
      await expect(status).toHaveText("Saved", { timeout: SAVE_MS })
      const saved = await head()
      expect(BigInt(saved.version), "the person's save adds a version").toBeGreaterThan(BigInt(after))
      return saved
    }
    /** Gives the document back, so that somebody else can take it. */
    const stop = async () => {
      await host.getByRole("button", { name: "Stop editing", exact: true }).click()
      await expect(status).toHaveText("View only", { timeout: 60_000 })
    }
    return { host, status, ready, focus, draw, save, stop }
  }

  const page = await (await signedIn(browser)).newPage()
  const mine = editor(page)
  await page.goto(N.editorURL(ref))
  await mine.ready(ref.initVersion)
  await mine.draw(-140)
  let doc = await mine.save(ref.initVersion)
  const first = addedRectangle(sample, doc.raw)
  expectKept(sample, doc.raw)
  // A reload of the page would take this away.
  await page.evaluate(() => { document.documentElement.dataset.sameLoad = "yes" })
  const agentVersionOpens = async (version: string, action: string, burst = false) => {
    await mine.ready(version)
    await expectAgentChange(mine.host, version, action, burst)
    await expect(page.locator("html"), "the page was not reloaded").toHaveAttribute("data-same-load", "yes")
  }

  // 1: the person holds the design with nothing unsaved. The editor hands it over and takes the agent's version.
  run = await sidecar.run(api, chat, "Add a caption to the weather card.", { allowEdits: { pageId: ref.pageId, version: doc.version } })
  expect((await run.tool("documents")).documents, "the run's document").toMatchObject([{ page_id: ref.pageId, app: "figcraft", write: true }])
  const caption = marker("agent")
  const [frame] = await find(run, { type: "frame", name: "Glass weather" }, doc.version)
  let version = expectSaved(await write(run, "node.create", { type: "text", name: caption, text: caption, parent: frame, x: 40, y: 700 }, doc.version), doc.version)
  const withAgent = await head()
  expect(withAgent.version).toBe(version)
  const captions = (bytes: Buffer) => [...layers(bytes).values()].filter((layer) => layer.name === caption).map(({ type, parent, characters }) => ({ type, parent, characters }))
  expect(captions(withAgent.raw)).toEqual([{ type: "text", parent: frame, characters: caption }])
  expect(layers(withAgent.raw).size, "the caption is the only new layer").toBe(layers(doc.raw).size + 1)
  expectKept(doc.raw, withAgent.raw)
  expect(box(layers(withAgent.raw).get(first.id)!), "the person's rectangle stays where it was").toEqual(box(first))
  await agentVersionOpens(version, "added a layer")
  await run.finish()

  // 2: the person draws and saves. The agent finds that rectangle, names it, colours it and makes it wider.
  await mine.draw(30)
  doc = await mine.save(version)
  const second = addedRectangle(withAgent.raw, doc.raw)
  run = await sidecar.run(api, chat, "Name my new rectangle and make it blue and wider.", { allowEdits: { pageId: ref.pageId, version: doc.version } })
  const before = rectangles(withAgent.raw).map((layer) => layer.id)
  const found = (await find(run, { type: "rectangle" }, doc.version)).filter((id) => !before.includes(id))
  expect(found, "the agent finds the rectangle the person just saved").toEqual([second.id])
  const seen = answered<{ id: number; width: number; height: number }>(await read(run, "node.get", { id: found[0] }), doc.version)
  expect(seen.id).toBe(second.id)
  expect(seen.width).toBeCloseTo(second.width, 1)
  let named = marker("checked")
  version = expectSaved(await write(run, "node.set", { ids: [seen.id], props: { name: named, fill: "#2563EB", width: seen.width + 40 } }, doc.version), doc.version)
  const afterSet = await head()
  expect(afterSet.version).toBe(version)
  const expectChanged = (bytes: Buffer) => {
    const layer = layers(bytes).get(second.id)!
    expect(layer).toMatchObject({ type: "rectangle", name: named, parent: second.parent })
    expect(layer.width).toBeCloseTo(second.width + 40, 1)
    expect(layer.height).toBeCloseTo(second.height, 1)
    expect(colour(layer)).toBe("#2563EB")
  }
  expectChanged(afterSet.raw)
  expect(layers(afterSet.raw).size, "no layer was added").toBe(layers(doc.raw).size)
  expectKept(doc.raw, afterSet.raw, [second.id])
  await agentVersionOpens(version, "changed a layer")

  // The agent goes on in the same run, without waiting for the editor. A clean editor lets every write
  // through and then belongs to the person again: point 3 starts with their next change.
  for (let i = 0; i < 3; i++) {
    named = marker("checked")
    version = expectSaved(await write(run, "node.set", { ids: [seen.id], props: { name: named } }, version), version)
  }
  const afterAll = await head()
  expect(afterAll.version).toBe(version)
  expectChanged(afterAll.raw)
  expectKept(afterSet.raw, afterAll.raw, [second.id])
  await agentVersionOpens(version, "changed a layer", true)

  // 3: the person has an unsaved rectangle. The agent waits, is refused, and the rectangle is not lost.
  const saves = await holdSaves(page)
  await mine.draw(-55)
  const takesOver = { ids: [seen.id], props: { name: "agent took this", fill: "#FF0000" } }
  const waiting = write(run, "node.set", takesOver, version)
  const handover = mine.host.getByTestId("craft-agent-handover")
  await expect(handover, "the person is asked").toContainText(`${agent.name} wants to edit`, { timeout: 30_000 })
  await handover.getByRole("button", { name: "Keep editing", exact: true }).click()
  await expect(handover).toBeHidden()
  const refused = await waiting
  expectRefused(refused, "holder_human")
  expect(refused.refusal?.detail, "the agent learns the person was asked").toMatchObject({ asked: true })
  expect((await head()).version, "nothing was written").toBe(version)
  await expect(mine.status, "the rectangle is still in the editor").toHaveText("Unsaved changes · save in the app")
  await saves.release()
  // The button took the keyboard away from the design.
  await mine.focus()
  const saved = await mine.save(version)
  const third = addedRectangle(afterAll.raw, saved.raw)
  expectKept(afterAll.raw, saved.raw)
  expectChanged(saved.raw)

  // 3: with that saved, a write from the version the agent read before is refused as well.
  expectRefused(await write(run, "node.set", takesOver, version), "version_moved")
  const kept = await head()
  expect(kept.version, "nothing was written").toBe(saved.version)
  expect(kept.raw.equals(saved.raw), "the saved design is unchanged").toBe(true)
  await run.finish()

  // 4: the same design, open beside the chat, without "Allow agent edits".
  run = await sidecar.run(api, chat, "Which rectangle did I draw last?", { open: { pageId: ref.pageId, version: kept.version } })
  expect((await run.tool("documents")).documents).toMatchObject([{ page_id: ref.pageId, write: false }])
  expect(await find(run, { type: "rectangle" }, kept.version), "reading stays possible").toContain(third.id)
  expectRefused(await write(run, "node.set", { ids: [third.id], props: { fill: "#FF0000" } }, kept.version), "refused_by_consent")
  expectRefused(await run.forged("call", { tool: "node.find", params: { type: "rectangle" } }), "not_bound")
  expect((await head()).version, "nothing was written").toBe(kept.version)
  await run.finish()
  await mine.stop()
  await page.context().close()

  // 5
  const again = await (await signedIn(browser)).newPage()
  const reopenedEditor = editor(again)
  await again.goto(N.editorURL(ref))
  await reopenedEditor.ready(kept.version)
  const reopened = await head()
  expectKept(sample, reopened.raw)
  expect(box(layers(reopened.raw).get(first.id)!)).toEqual(box(first))
  expect(captions(reopened.raw)).toEqual([{ type: "text", parent: frame, characters: caption }])
  expectChanged(reopened.raw)
  expect(box(layers(reopened.raw).get(third.id)!)).toEqual(box(third))
  const restored = await restoreFromHistory(api, again, ref, "figcraft", original)
  await reopenedEditor.ready(restored.version)
  await reopenedEditor.stop()
  await again.context().close()

  // 5: the restored document opens once more and takes the next save.
  const lastPage = await (await signedIn(browser)).newPage()
  await lastPage.goto(N.editorURL(ref))
  const afterRestore = editor(lastPage)
  await afterRestore.ready(restored.version)
  expect((await head()).raw.equals(original.raw), "opening it changed nothing").toBe(true)
  await afterRestore.draw(-140)
  const next = await afterRestore.save(restored.version)
  addedRectangle(original.raw, next.raw)
  expectKept(original.raw, next.raw)
  await afterRestore.stop()
  await lastPage.context().close()
})
