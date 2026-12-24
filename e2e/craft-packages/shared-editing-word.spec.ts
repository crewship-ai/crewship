// The scenario is in shared-document.ts.
import { expect } from "@playwright/test"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, expectSaved, openChat, read, write } from "./agent-run"
import { createDocument, expectClosedToOthers, holdSaves, marker, restore, SAVE_MS, sharedEditingTest, signedIn, stored, type Stored } from "./shared-document"

const says = (doc: Stored, text: string) => doc.raw.toString("utf8").toLowerCase().includes(text.toLowerCase())

sharedEditingTest("wordcraft", "Word", 0, async ({ api, agent, sidecar, browser }) => {
  const chat = await openChat(api, agent)
  const ref = await createDocument(api, "wordcraft", chat)
  const page = await (await signedIn(browser)).newPage()
  // The editor draws on a canvas: what it shows is the version it last fetched.
  const shown: { version: string; text: string }[] = []
  page.on("response", (response) => {
    if (response.request().method() !== "GET" || !new URL(response.url()).pathname.endsWith("/craft/document") || response.status() !== 200) return
    void response.json().then((body: { version: string | number; bytes: string }) =>
      shown.push({ version: String(body.version), text: Buffer.from(body.bytes, "base64").toString("utf8").toLowerCase() }), () => {})
  })
  const expectShown = (version: string, text: string) =>
    expect.poll(() => shown.some((s) => s.version === version && s.text.includes(text)), { timeout: 60_000, message: `the open editor takes version ${version} without a reload` }).toBe(true)
  const editing = async () => {
    // After a hand-over the editor may still be taking the document back.
    const edit = page.getByRole("button", { name: "Edit", exact: true })
    const ready = page.getByRole("region", { name: "WordCraft document" }).getByRole("status").filter({ hasText: /Ready to edit|^Saved/ }).first()
    await expect(edit.or(ready).first()).toBeVisible({ timeout: 60_000 })
    if (await edit.isVisible()) return N.acquire(page, "wordcraft")
    const frame = await N.frameOf(page, "wordcraft")
    await frame.locator("canvas").first().click({ position: { x: 678, y: 324 } })
    return frame
  }
  const personSaves = async (text: string, after: string) => {
    await N.typeMarker(page, await editing(), "wordcraft", text, "")
    await page.keyboard.press("Control+s")
    await expect.poll(async () => says(await stored(api, ref, "wordcraft"), text), { timeout: SAVE_MS, message: "the person's text is saved" }).toBe(true)
    const { version } = await stored(api, ref, "wordcraft")
    expect(BigInt(version)).toBeGreaterThan(BigInt(after))
    return version
  }

  await N.openEditor(page, ref)
  const first = marker("person")
  let version = await personSaves(first, ref.initVersion)

  // 1: the person holds the document with nothing unsaved. The editor hands it over and takes the agent's version.
  const agentFirst = marker("agent")
  let run = await sidecar.run(api, chat, "Add a paragraph to the document.", { allowEdits: { pageId: ref.pageId, version } })
  await run.documents({ page_id: ref.pageId, app: "wordcraft", write: true })
  version = expectSaved(await write(run, "insert_paragraph", { after: 0, text: agentFirst }, version), version)
  const withAgent = await stored(api, ref, "wordcraft")
  expect(withAgent.version).toBe(version)
  expect(says(withAgent, first) && says(withAgent, agentFirst), "version by the agent keeps the person's text").toBe(true)
  await expectShown(version, agentFirst)
  await run.finish()

  // 2: the person saves, the agent reads it and changes that very text.
  const second = marker("person")
  version = await personSaves(second, version)
  run = await sidecar.run(api, chat, "Mark my last sentence as checked.", { allowEdits: { pageId: ref.pageId, version } })
  const answer = await read(run, "read_document")
  expect(answer, "the agent reads the saved version").toMatchObject({ http: 200, status: "read", version: Number(version) })
  const seen = JSON.stringify(answer.result).match(new RegExp(second, "i"))?.[0]
  expect(seen, "the agent reads what the person just saved").toBeTruthy()
  version = expectSaved(await write(run, "replace_text", { find: seen, replace: `${seen} checked` }, version), version)
  expect(says(await stored(api, ref, "wordcraft"), `${second} checked`)).toBe(true)
  await expectShown(version, `${second} checked`)

  // 3: the person is typing. The agent waits, is refused, and nothing the person typed is lost.
  const third = marker("person")
  const frame = await editing()
  const saves = await holdSaves(page)
  await N.typeMarker(page, frame, "wordcraft", third, "")
  await expect.poll(() => N.status(page), { timeout: SAVE_MS, message: "the editor has unsaved text" }).toMatch(/^(Unsaved draft|Saving)/)
  const waiting = write(run, "replace_text", { find: seen, replace: "agent took this" }, version)
  await expect(page.locator('[data-craft-banner="handover"]'), "the person is asked").toContainText(agent.name, { timeout: 15_000 })
  await page.getByRole("button", { name: "Keep editing", exact: true }).click()
  const refused = await waiting
  expectRefused(refused, "holder_human")
  expect(refused.refusal?.detail, "the agent learns the person was asked").toMatchObject({ asked: true })
  expect((await stored(api, ref, "wordcraft")).version, "nothing was written").toBe(version)
  await saves.release()
  await page.keyboard.press("Control+s")
  await expect.poll(async () => says(await stored(api, ref, "wordcraft"), third), { timeout: SAVE_MS, message: "the person's text is saved after the refusal" }).toBe(true)

  // 3: with that saved, a write from the version the agent read before is refused as well.
  const saved = await stored(api, ref, "wordcraft")
  expectRefused(await write(run, "replace_text", { find: seen, replace: "agent took this" }, version), "version_moved")
  const kept = await stored(api, ref, "wordcraft")
  expect(kept.version).toBe(saved.version)
  expect(says(kept, third) && !says(kept, "agent took this"), "the person's saved text stays").toBe(true)
  await run.finish()

  // 4: the same document, open beside the chat, without "Allow agent edits".
  run = await sidecar.run(api, chat, "What does the document say?", { open: { pageId: ref.pageId, version: kept.version } })
  await run.documents({ page_id: ref.pageId, write: false })
  expect((await read(run, "read_document")).status, "reading stays possible").toBe("read")
  expectRefused(await write(run, "insert_paragraph", { after: 0, text: "agent without permission" }, kept.version), "refused_by_consent")
  expectRefused(await run.forged("call", { tool: "read_document", params: {} }), "not_bound")
  expect((await stored(api, ref, "wordcraft")).version, "nothing was written").toBe(kept.version)
  await run.finish()
  await expectClosedToOthers(api, ref, "wordcraft", agent, { read: ["read_document", {}], write: ["insert_paragraph", { after: 0, text: "another agent" }] })
  await page.context().close()

  // 5
  const again = await (await signedIn(browser)).newPage()
  await N.openEditor(again, ref)
  const reopened = await stored(api, ref, "wordcraft")
  for (const text of [first, agentFirst, `${second} checked`, third]) expect(says(reopened, text), `reopened document holds ${text}`).toBe(true)
  await again.context().close()
  const restored = await restore(api, ref, "wordcraft", withAgent.version)
  expect(restored.raw.equals(withAgent.raw), "the restored version is the older one, byte for byte").toBe(true)
})
