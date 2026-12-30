// The scenario is in shared-document.ts. Before it, the agent creates a drawing of its own.
import { randomInt, randomUUID } from "node:crypto"
import { readFileSync } from "node:fs"
import { expect, type Page } from "@playwright/test"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, expectSaved, openChat, read, write, type AgentRun } from "./agent-run"
import { restoreFromHistory } from "./version-history"
import { createDocument, expectAgentChange, holdSaves, marker, SAVE_MS, sharedEditingTest, signedIn, stored } from "./shared-document"

type Point = [number, number]
type Line = [Point, Point]
interface Entity { type: string; groups: Map<string, string> }

/** The entities of the drawing itself by handle, with the first value of each group code. */
function entities(bytes: Buffer): Map<string, Entity> {
  const rows = bytes.toString("latin1").split(/\r?\n/).map((row) => row.trim())
  const found: Entity[] = []
  let section = "", entity: Entity | undefined
  for (let i = 0; i + 1 < rows.length; i += 2) {
    const code = rows[i], value = rows[i + 1]
    if (code !== "0") {
      if (entity && !entity.groups.has(code)) entity.groups.set(code, value)
      continue
    }
    entity = undefined
    if (value === "SECTION") section = rows[i + 3]
    else if (value === "ENDSEC") section = ""
    else if (section === "ENTITIES") found.push(entity = { type: value, groups: new Map() })
  }
  const byHandle = new Map(found.map((e) => [e.groups.get("5") ?? "", e]))
  expect(byHandle.size, "every entity has its own handle").toBe(found.length)
  return byHandle
}

const at = (entity: Entity | undefined, x: string, y: string): Point => [Number(entity?.groups.get(x)), Number(entity?.groups.get(y))]
const lineOf = (entity: Entity | undefined): Line => [at(entity, "10", "20"), at(entity, "11", "21")]
const key = (line: Line) => line.flat().map((n) => n.toFixed(6)).join(",")
const lines = (bytes: Buffer) => [...entities(bytes).values()].filter((e) => e.type === "LINE").map((e) => key(lineOf(e))).sort()
const plus = (before: string[], ...added: Line[]) => [...before, ...added.map(key)].sort()
const texts = (bytes: Buffer) => [...entities(bytes).values()].filter((e) => e.type === "TEXT").map((e) => ({ text: e.groups.get("1"), at: at(e, "10", "20") }))
function counts(bytes: Buffer): Record<string, number> {
  const out: Record<string, number> = {}
  for (const { type } of entities(bytes).values()) out[type] = (out[type] ?? 0) + 1
  return out
}

/** A line as the person types it: the second point is relative to the first. */
const DELTA: Point = [789, 1234]
const newLine = (hundreds: number): Line => {
  const x = hundreds * 100 + randomInt(100), y = randomInt(100, 1000)
  return [[x, y], [x + DELTA[0], y + DELTA[1]]]
}

/** The agent looks for a line where the person drew it and gets its handle and ends. */
async function findLine(run: AgentRun, line: Line, version: string) {
  const [[x1, y1], [x2, y2]] = line
  const answer = await read(run, "entities", { type: "LINE", window: [[x1 - 1, y1 - 1], [x2 + 1, y2 + 1]], crossing: true, limit: 200 })
  expect(answer, `the agent reads the saved version: ${JSON.stringify(answer.refusal)}`).toMatchObject({ http: 200, status: "read", version: Number(version) })
  type Seen = { handle: string; geometry: { a: { x: number; y: number }; b: { x: number; y: number } } }
  const seen = (answer.result as { entities: Seen[] }).entities
    .map(({ handle, geometry: { a, b } }) => ({ handle, line: [[a.x, a.y], [b.x, b.y]] as Line }))
    .filter((e) => key(e.line) === key(line))
  expect(seen, "the agent reads the line the person drew").toHaveLength(1)
  return seen[0]
}

sharedEditingTest("cadcraft", "CAD", 0, async ({ api, agent, sidecar, browser }) => {
  const sample = readFileSync(new URL("../../public/craft-samples/apartment.dxf", import.meta.url))
  const chat = await openChat(api, agent)
  const ref = await createDocument(api, "cadcraft", chat, sample)
  const head = () => stored(api, ref, "cadcraft")
  const original = await head()

  // 0: in another chat the agent creates an empty drawing and draws into it. The person reads the result.
  let run = await sidecar.run(api, await openChat(api, agent), "Create a drawing with one line.")
  const name = marker("drawing")
  const created = await run.tool("create", { app: "cad", name, request_id: randomUUID() })
  expect(created, `create: ${JSON.stringify(created.refusal)}`).toMatchObject({ http: 201, status: "created", app: "cadcraft", name, version: 1 })
  const made = { ...ref, pageId: created.page_id! }
  expect((await run.tool("documents")).documents).toMatchObject([{ page_id: made.pageId, app: "cadcraft", version: 1, write: true, source: "created" }])
  expect(entities((await stored(api, made, "cadcraft")).raw).size, "the new drawing is empty").toBe(0)
  const overview = await read(run, "drawing.inspect", {}, made.pageId)
  expect(overview.status, `drawing.inspect: ${JSON.stringify(overview.refusal)}`).toBe("read")
  const drawn = newLine(1)
  const madeVersion = expectSaved(await write(run, "line", { points: drawn }, String(overview.version), made.pageId), "1")
  const madeDrawing = await stored(api, made, "cadcraft")
  expect(madeDrawing.version).toBe(madeVersion)
  expect(lines(madeDrawing.raw), "the person reads the agent's line").toEqual([key(drawn)])
  await run.finish()

  const editor = (page: Page) => {
    const host = page.getByTestId("file-craft-editor")
    const status = host.getByTestId("craft-status-bar").getByRole("status")
    const canvas = host.frameLocator("iframe").locator("canvas")
    /** The editor shows `version` and the person can draw. */
    const ready = async (version: string) => {
      await expect(host, `the editor shows version ${version}`).toHaveAttribute("data-shown-version", version, { timeout: 60_000 })
      await expect(status, "the person can edit").toHaveText(/^Editing/, { timeout: 60_000 })
    }
    const focus = async () => {
      await canvas.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
      await canvas.click({ position: { x: 530, y: 420 } })
    }
    const draw = async ([[x, y]]: Line) => {
      await focus()
      for (const command of ["line", `${x},${y}`, DELTA.join(",")]) {
        await page.keyboard.type(command, { delay: 45 })
        await page.keyboard.press("Enter")
      }
      await page.keyboard.press("Escape")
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
  const first = newLine(2)
  await mine.draw(first)
  let doc = await mine.save(ref.initVersion)
  expect(lines(doc.raw), "the sample's lines and the person's").toEqual(plus(lines(sample), first))
  for (const type of ["CIRCLE", "ARC", "LWPOLYLINE"]) {
    expect(counts(doc.raw)[type], `the sample's ${type} entities stay`).toBeGreaterThanOrEqual(counts(sample)[type])
  }
  // A reload of the page would take this away.
  await page.evaluate(() => { document.documentElement.dataset.sameLoad = "yes" })
  const agentVersionOpens = async (version: string, action: string, burst = false) => {
    await mine.ready(version)
    await expectAgentChange(mine.host, version, action, burst)
    await expect(page.locator("html"), "the page was not reloaded").toHaveAttribute("data-same-load", "yes")
  }

  // 1: the person holds the drawing with nothing unsaved. The editor hands it over and takes the agent's version.
  run = await sidecar.run(api, chat, "Label the line I drew.", { allowEdits: { pageId: ref.pageId, version: doc.version } })
  expect((await run.tool("documents")).documents, "the run's document").toMatchObject([{ page_id: ref.pageId, app: "cadcraft", write: true }])
  const label = marker("agent")
  const labelled = await findLine(run, first, doc.version)
  let version = expectSaved(await write(run, "text", { at: labelled.line[1], text: label, height: 100 }, doc.version), doc.version)
  const withAgent = await head()
  expect(withAgent.version).toBe(version)
  expect(texts(withAgent.raw), "the agent's label is at the end of the line").toEqual([{ text: label, at: first[1] }])
  expect(lines(withAgent.raw), "the agent's version keeps every line").toEqual(lines(doc.raw))
  expect(counts(withAgent.raw), "the label is the only new entity").toEqual({ ...counts(doc.raw), TEXT: 1 })
  await agentVersionOpens(version, "added text")
  await run.finish()

  // 2: the person draws and saves. The agent finds that line and moves it.
  const second = newLine(3)
  await mine.draw(second)
  doc = await mine.save(version)
  expect(lines(doc.raw)).toEqual(plus(lines(withAgent.raw), second))
  run = await sidecar.run(api, chat, "Move my new line.", { allowEdits: { pageId: ref.pageId, version: doc.version } })
  const seen = await findLine(run, second, doc.version)
  const [dx, dy] = [randomInt(2000, 3000), -randomInt(2000, 3000)]
  version = expectSaved(await write(run, "move", { handles: [seen.handle], delta: [dx, dy] }, doc.version), doc.version)
  let moved = seen.line.map(([x, y]) => [x + dx, y + dy]) as Line
  const afterMove = await head()
  expect(afterMove.version).toBe(version)
  expect(key(lineOf(entities(afterMove.raw).get(seen.handle))), "the person's own line was moved").toBe(key(moved))
  expect(lines(afterMove.raw), "and nothing else").toEqual(plus(lines(doc.raw).filter((line) => line !== key(second)), moved))
  expect(counts(afterMove.raw)).toEqual(counts(doc.raw))
  await agentVersionOpens(version, "moved 1 object")

  // The agent goes on in the same run, without waiting for the editor. A clean editor lets every write
  // through and then belongs to the person again: point 3 starts with their next change.
  for (const step of [[100, 0], [0, 100], [100, 100]]) {
    version = expectSaved(await write(run, "move", { handles: [seen.handle], delta: step }, version), version)
    moved = moved.map(([x, y]) => [x + step[0], y + step[1]]) as Line
  }
  const afterAll = await head()
  expect(afterAll.version).toBe(version)
  expect(lines(afterAll.raw), "all three moves are saved").toEqual(plus(lines(doc.raw).filter((line) => line !== key(second)), moved))
  await agentVersionOpens(version, "moved 1 object", true)

  // 3: the person has an unsaved line. The agent waits, is refused, and the line is not lost.
  const third = newLine(4)
  const saves = await holdSaves(page)
  await mine.draw(third)
  const takesOver = { handles: [seen.handle], delta: [5000, 5000] }
  const waiting = write(run, "move", takesOver, version)
  const handover = mine.host.getByTestId("craft-agent-handover")
  await expect(handover, "the person is asked").toContainText(`${agent.name} wants to edit`, { timeout: 30_000 })
  await handover.getByRole("button", { name: "Keep editing", exact: true }).click()
  await expect(handover).toBeHidden()
  const refused = await waiting
  expectRefused(refused, "holder_human")
  expect(refused.refusal?.detail, "the agent learns the person was asked").toMatchObject({ asked: true })
  expect((await head()).version, "nothing was written").toBe(version)
  await expect(mine.status, "the line is still in the editor").toHaveText("Unsaved changes · save in the app")
  await saves.release()
  // The button took the keyboard away from the drawing. Escape ends the selection this click starts.
  await mine.focus()
  await page.keyboard.press("Escape")
  const saved = await mine.save(version)
  expect(lines(saved.raw), "the person's line is saved after the refusal").toEqual(plus(lines(afterAll.raw), third))

  // 3: with that saved, a write from the version the agent read before is refused as well.
  expectRefused(await write(run, "move", takesOver, version), "version_moved")
  const kept = await head()
  expect(kept.version, "nothing was written").toBe(saved.version)
  expect(kept.raw.equals(saved.raw), "the saved drawing is unchanged").toBe(true)
  await run.finish()

  // 4: the same drawing, open beside the chat, without "Allow agent edits".
  run = await sidecar.run(api, chat, "Where is my last line?", { open: { pageId: ref.pageId, version: kept.version } })
  expect((await run.tool("documents")).documents).toMatchObject([{ page_id: ref.pageId, write: false }])
  const last = await findLine(run, third, kept.version)
  expectRefused(await write(run, "move", { handles: [last.handle], delta: [5000, 5000] }, kept.version), "refused_by_consent")
  expectRefused(await run.forged("call", { tool: "entities", params: { type: "LINE" } }), "not_bound")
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
  expect(lines(reopened.raw), "the sample's lines, the person's and the one the agent moved").toEqual(plus(lines(sample), first, moved, third))
  expect(texts(reopened.raw)).toEqual([{ text: label, at: first[1] }])
  const restored = await restoreFromHistory(api, again, ref, "dxf", original)
  await reopenedEditor.ready(restored.version)
  await reopenedEditor.stop()
  await again.context().close()

  // 5: the restored document opens once more and takes the next save.
  const lastPage = await (await signedIn(browser)).newPage()
  await lastPage.goto(N.editorURL(ref))
  const afterRestore = editor(lastPage)
  await afterRestore.ready(restored.version)
  expect((await head()).raw.equals(original.raw), "opening it changed nothing").toBe(true)
  const fourth = newLine(5)
  await afterRestore.draw(fourth)
  expect(lines((await afterRestore.save(restored.version)).raw), "version 1 and the new line").toEqual(plus(lines(original.raw), fourth))
  await afterRestore.stop()
  await lastPage.context().close()
})
