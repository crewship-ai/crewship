// The scenario is in shared-document.ts.
import { expect } from "@playwright/test"
import { emptyGridCraftWorkbook } from "../../lib/mooring/gridcraft-empty-workbook"
import { strFromU8, unzipSync } from "fflate"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, expectSaved, openChat, read, write } from "./agent-run"
import { createChatDocument, expectClosedToOthers, holdSaves, marker, query, restore, SAVE_MS, sharedEditingTest, signedIn, stored } from "./shared-document"

/** One cell of the first worksheet, as text. */
function cell(bytes: Buffer, address: string): string | undefined {
  const files = unzipSync(bytes)
  const sheet = strFromU8(files["xl/worksheets/sheet1.xml"])
  const found = sheet.match(new RegExp(`<(?:\\w+:)?c\\b([^>]*\\br="${address}"[^>]*?)(?:/>|>([\\s\\S]*?)</(?:\\w+:)?c>)`))
  if (!found?.[2]) return undefined
  const text = (xml: string) => [...xml.matchAll(/<(?:\w+:)?t\b[^>]*>([\s\S]*?)<\/(?:\w+:)?t>/g)].map((m) => m[1]).join("")
  const value = found[2].match(/<(?:\w+:)?v\b[^>]*>([\s\S]*?)<\/(?:\w+:)?v>/)?.[1]
  if (!/\bt="s"/.test(found[1])) return /\bt="inlineStr"/.test(found[1]) ? text(found[2]) : value
  const strings = [...strFromU8(files["xl/sharedStrings.xml"]).matchAll(/<(?:\w+:)?si\b[^>]*?(?:\/>|>([\s\S]*?)<\/(?:\w+:)?si>)/g)]
  return text(strings[Number(value)]?.[1] ?? "")
}

sharedEditingTest("gridcraft", "Sheet", 1, async ({ api, agent, sidecar, browser }) => {
  const chat = await openChat(api, agent)
  const ref = await createChatDocument(api, agent, chat, "xlsx", emptyGridCraftWorkbook())
  const url = `/chat/${agent.slug}?session=${chat}&${query}`
  const openSheet = async () => {
    const page = await (await signedIn(browser)).newPage()
    await page.goto(url)
    await page.getByRole("button", { name: `Open ${ref.name}`, exact: true }).click({ timeout: 60_000 })
    await expect(page.getByTestId("sheet-panel-state")).toHaveAttribute("data-editing", "true", { timeout: 60_000 })
    const frame = await N.frameOf(page, "gridcraft")
    await frame.locator("canvas").first().click({ position: { x: 54, y: 240 } })
    return { page, frame, state: page.getByTestId("sheet-panel-state") }
  }
  const head = () => stored(api, ref, "gridcraft")
  const expectCell = (address: string, value: string) =>
    expect.poll(async () => cell((await head()).raw, address), { timeout: SAVE_MS, message: `the saved workbook holds ${value} in ${address}` }).toBe(value)

  const { page, frame, state } = await openSheet()
  const type = async (address: string, value: string) => {
    await N.typeMarker(page, frame, "gridcraft", value, address)
    await expect(state).toHaveAttribute("data-dirty", "true")
  }

  // 1: the person has an unsaved cell. The agent's cell reaches them, and both are saved.
  const mine = marker("person"), theirs = marker("agent")
  let version = (await head()).version
  let run = await sidecar.run(api, chat, "Fill in B2.", { allowEdits: { pageId: ref.pageId, version } })
  await run.documents({ page_id: ref.pageId, app: "gridcraft", write: true })
  let saves = await holdSaves(page)
  await type("C2", mine)
  const agentVersion = expectSaved(await write(run, "set_cell", { cell: "B2", input: theirs }, version), version)
  const byAgent = await head()
  expect(byAgent.version).toBe(agentVersion)
  expect(cell(byAgent.raw, "B2")).toBe(theirs)
  await saves.release()
  await page.keyboard.press("Control+s")
  await expectCell("C2", mine)
  await expectCell("B2", theirs)
  version = (await head()).version
  await expect(state, "the open editor shows the merged version").toHaveAttribute("data-version", version, { timeout: SAVE_MS })
  await expect(state).toHaveText("Saved")
  await run.finish()

  // 2
  const second = marker("person")
  await type("B3", second)
  await page.keyboard.press("Control+s")
  await expectCell("B3", second)
  version = (await head()).version
  run = await sidecar.run(api, chat, "Check B3 and note it in C3.", { allowEdits: { pageId: ref.pageId, version } })
  const answer = await read(run, "read_range", { range: "B3:B3" })
  expect(answer.status, `read_range: ${JSON.stringify(answer.refusal)}`).toBe("read")
  expect(JSON.stringify(answer.result), "the agent reads what the person just saved").toContain(second)
  const before = version
  version = expectSaved(await write(run, "set_cell", { cell: "C3", input: `${second} checked` }, version), version)
  await expectCell("C3", `${second} checked`)
  await expect(state, "the open editor takes the agent's version without a reload").toHaveAttribute("data-version", version, { timeout: SAVE_MS })

  // 3, saved: the agent still works from the version before the person's save.
  const third = marker("person")
  await type("B4", third)
  await page.keyboard.press("Control+s")
  await expectCell("B4", third)
  const saved = await head()
  expectRefused(await write(run, "set_cell", { cell: "B4", input: "agent took this" }, before), "version_moved")
  expect((await head()).version, "nothing was written").toBe(saved.version)
  await run.finish()

  // 3, not saved yet: the agent's value is stored, the person is told and can take their own text away.
  run = await sidecar.run(api, chat, "Fill in B5.", { allowEdits: { pageId: ref.pageId, version: saved.version } })
  const unsaved = marker("person"), won = marker("agent")
  saves = await holdSaves(page)
  await type("B5", unsaved)
  expectSaved(await write(run, "set_cell", { cell: "B5", input: won }, saved.version), saved.version)
  await saves.release()
  await page.keyboard.press("Control+s")
  const conflict = page.getByTestId("sheet-agent-conflict")
  await expect(conflict).toContainText("B5", { timeout: SAVE_MS })
  await expect(conflict).toContainText("Your changes are kept.")
  const downloading = page.waitForEvent("download")
  await conflict.getByRole("button", { name: "Download my copy" }).click()
  const copy = Buffer.concat(await (await (await downloading).createReadStream()).toArray())
  expect(cell(copy, "B5"), "the downloaded copy holds the person's own text").toBe(unsaved)
  await expectCell("B5", won)
  await run.finish()

  // 4
  const current = await head()
  run = await sidecar.run(api, chat, "What is in the Sheet?", { open: { pageId: ref.pageId, version: current.version } })
  await run.documents({ page_id: ref.pageId, write: false })
  expect((await read(run, "read_range", { range: "B2:C5" })).status, "reading stays possible").toBe("read")
  expectRefused(await write(run, "set_cell", { cell: "D2", input: "agent without permission" }, current.version), "refused_by_consent")
  expectRefused(await run.forged("call", { tool: "read_range", params: { range: "B2:C5" } }), "not_bound")
  expect((await head()).version, "nothing was written").toBe(current.version)
  await run.finish()
  await expectClosedToOthers(api, ref, "gridcraft", agent, { read: ["read_range", { range: "B2:C5" }], write: ["set_cell", { cell: "D2", input: "another agent" }] })
  await page.context().close()

  // 5
  const again = await openSheet()
  await expect(again.state).toHaveAttribute("data-version", current.version)
  const reopened = await head()
  expect(Object.fromEntries(["B2", "C2", "B3", "C3", "B4", "B5"].map((a) => [a, cell(reopened.raw, a)])))
    .toEqual({ B2: theirs, C2: mine, B3: second, C3: `${second} checked`, B4: third, B5: won })
  await again.page.context().close()
  const restored = await restore(api, ref, "gridcraft", agentVersion)
  expect(cell(restored.raw, "B2")).toBe(theirs)
  expect(cell(restored.raw, "B3"), "the restored version is from before the person's later cells").toBeUndefined()
})
