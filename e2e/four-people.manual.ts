/**
 * pnpm exec playwright test -c playwright.four-people.config.ts
 * Set COLLAB_FOUR_TEST=1, PLAYWRIGHT_BASE_URL (test origin), COLLAB_WORKSPACE_ID
 * and COLLAB_{OWNER,EDITOR1,EDITOR2,EDITOR3}_{EMAIL,PASSWORD}. Use four distinct
 * names in one isolated test workspace (owner + three members without inherited
 * page access). Demo members use baseline, issue-create and routine-run. The
 * latter two each have one additional capability unrelated to pages.
 * Set TEST_EXPECTED_ORIGIN, TEST_EXPECTED_WORKSPACE_SLUG and TEST_LEDGER_DIR.
 * For interrupted runs see fixtures/test-page-ledger.ts. Keep Docs enabled and Word and Sheet open. COLLAB_SCRATCHPAD is optional.
 */
import { test as base, expect, type Page } from "@playwright/test"
import { randomUUID } from "node:crypto"
import { mkdir, writeFile } from "node:fs/promises"
import { throwawayRefusal } from "./throwaway-guard"
import { loginStorageState } from "./acceptance/prd/auth"
import { APPLICATIONS, NativePage } from "./acceptance/prd/craft-lease/native"
import { lockButton, lockControls } from "./acceptance/prd/craft-session/frame"
import { frameOf, typeMarker } from "./acceptance/prd/drafts-crash/native"
import { initializeNative, testContent } from "./fixtures/native-test-content"

import { cleanupTrackedPage, createTrackedPage, required, target, verifyAccount } from "./fixtures/test-page-ledger"

type Person = { page: Page; id: string; name: string }
type Scenario = {
  people: Person[]
  ws: string
  id: string
  url: (suffix: string) => string
  measure: (label: string, run: () => Promise<void>) => Promise<void>
  shots: (label: string) => Promise<void>
}

const test = base.extend<{ scenario: Scenario }, { people: Person[] }>({
  people: [async ({ browser }, provide) => {
    if (required("COLLAB_FOUR_TEST") !== "1") throw new Error("Explicit test opt-in required")
    const { origin } = target("four")
    if (process.env.COLLAB_THROWAWAY_NAME) {
      const refusal = throwawayRefusal(process.env, origin, [])
      if (refusal) throw new Error(refusal)
    }
    const accounts = ["OWNER", "EDITOR1", "EDITOR2", "EDITOR3"].map(role => ({
      email: required("COLLAB_" + role + "_EMAIL"),
      password: required("COLLAB_" + role + "_PASSWORD"),
    }))
    expect(new Set(accounts.map(a => a.email.toLowerCase())).size).toBe(4)
    const people: Person[] = []
    try {
      for (const account of accounts) {
        const storageState = await loginStorageState(origin, account)
        const page = await browser.newPage({ baseURL: origin, storageState, viewport: { width: 1440, height: 900 } })
        const user = await verifyAccount(page.request, "four", people.length ? "MEMBER" : "OWNER", account.email)
        people.push({ page, ...user })
      }
      expect(new Set(people.map(p => p.id)).size).toBe(4)
      expect(new Set(people.map(p => p.name)).size).toBe(4)
      await provide(people)
    } finally {
      await Promise.all(people.map(p => p.page.close()))
    }
  }, { scope: "worker" }],

  scenario: async ({ people }, provide, info) => {
    await mkdir(info.outputDir, { recursive: true })
    const ws = required("COLLAB_WORKSPACE_ID")
    const query = new URLSearchParams({ workspace_id: ws })
    const api = people[0].page.request
    const { slug, id, file } = await createTrackedPage(api, "four")
    const url = (suffix: string) => "/api/v1/pages/" + encodeURIComponent("@" + id) + suffix + "?" + query
    const times: Record<string, { ms: number; passed: boolean }> = {}
    const measure: Scenario["measure"] = async (label, run) => {
      const start = performance.now()
      let passed = false
      try {
        await run()
        passed = true
      } finally {
        times[label] = { ms: Math.round(performance.now() - start), passed }
      }
    }
    const shots = async (label: string) => {
      await Promise.all(people.map(({ page }, i) => page.screenshot({ path: info.outputPath(label + "-" + i + ".png"), timeout: 5000 })))
    }
    try {
      // Check all three before issuing even the first grant.
      for (const person of people.slice(1)) {
        const denied = await person.page.request.get(url(""), { maxRedirects: 0 })
        expect(denied.status(), "No inherited page access").toBe(404)
      }
      for (const person of people.slice(1)) {
        const grant = await api.put(url("/grants"), { data: { subject_type: "user", subject: person.id, level: "write" } })
        expect(grant.status()).toBe(200)
      }
      await provide({ people, ws, id, url, measure, shots })
    } finally {
      try {
        if (info.status !== "passed") await shots("failure")
        await Promise.all(people.map(p => p.page.goto("about:blank")))
      } finally {
        try {
          await cleanupTrackedPage(api, file)
        } finally {
          await writeFile(info.outputPath("timings.json"), JSON.stringify({ slug, times }, null, 2))
        }
      }
    }
  },
})

const editor = (page: Page) => page.locator("[data-docs-page] .ProseMirror")
const blocks = (page: Page) => editor(page).locator(":scope > p")
async function position(page: Page, index: number) {
  await blocks(page).nth(index).click()
  await page.keyboard.press("End")
}

test("Docs shares four carets, converges and enforces revocation", async ({ scenario }) => {
  const { people, id, ws, url, measure, shots } = scenario
  const owner = people[0].page
  const disconnected = people[3].page
  const initial = ["TEST", "TEST online", "TEST offline", "TEST fourth"]
  const content = initial.map((text, i) => ({
    type: "paragraph", attrs: { id: "p" + (i + 1) }, content: [{ type: "text", text }],
  }))
  const init = await owner.request.post(url("/document/initialize"), {
    data: { id: randomUUID(), schema: 5, page_id: id, body: { type: "doc", content } },
  })
  expect(init.status(), "Initialize TEST document " + (init.ok() ? "" : (await init.json()).error)).toBe(200)
  const views = () => Promise.all(people.map(p => blocks(p.page).allTextContents()))
  await measure("presence", async () => {
    await Promise.all(people.map(async ({ page }, i) => {
      await page.goto("/artifacts/" + id + "?" + new URLSearchParams({ workspace_id: ws }))
      await expect(editor(page)).toBeEditable()
      await expect(page.locator("button[data-status]")).toHaveAttribute("data-status", /^(live|saved)$/)
      await position(page, i)
    }))
    await Promise.all(people.map(async person => {
      const names = people.filter(p => p !== person).map(p => p.name).sort()
      const list = person.page.getByRole("list", { name: "People on this document" })
      for (const name of names) await expect(list.getByLabel(name, { exact: true })
        .or(list.getByLabel(name + " · editing", { exact: true }))).toBeVisible()
      const carets = editor(person.page).locator("[data-remote-caret]:visible")
      await expect.poll(() => carets.evaluateAll(nodes => nodes.map(n => n.getAttribute("data-name")).sort())).toEqual(names)
    }))
  })
  await shots("presence")
  // The same named caret has to follow its owner to a different paragraph.
  const ownerAt = (index: number) => Promise.all(people.slice(1).map(({ page }) =>
    blocks(page).nth(index).locator("[data-remote-caret]:visible").evaluateAll(
      (nodes, name) => nodes.some(n => n.getAttribute("data-name") === name), people[0].name)))
  await expect.poll(() => ownerAt(0)).toEqual([true, true, true])
  await position(owner, 1)
  await owner.keyboard.press("Home")
  await owner.keyboard.press("ArrowRight")
  await expect.poll(() => ownerAt(1)).toEqual([true, true, true])
  await expect.poll(() => ownerAt(0)).toEqual([false, false, false])
  await shots("moved")
  const tokens = ["abcd", "efgh", "ijkl", "mnop"]
  const expected = [...initial]
  const characters = [...(initial[0] + tokens.join(""))].sort()
  await measure("simultaneous", async () => {
    await Promise.all(people.map(p => position(p.page, 0)))
    await Promise.all(people.map((p, i) => p.page.keyboard.type(tokens[i], { delay: 35 })))
    // Equal text alone can mean four stale views. Check exact multiplicity too.
    await expect.poll(async () => {
      const all = await views()
      const first = all[0][0] ?? ""
      if (!all.every(v => v[0] === first)) return []
      expected[0] = first
      return [...first].sort()
    }).toEqual(characters)
    await expect.poll(views).toEqual(people.map(() => expected))
  })
  await disconnected.context().setOffline(true)
  try {
    await position(disconnected, 2)
    await disconnected.keyboard.type("-TEST-local")
    await position(owner, 1)
    await owner.keyboard.type("-TEST-remote")
    expected[1] += "-TEST-remote"
    await expect(blocks(people[1].page).nth(1)).toHaveText(expected[1])
    await expect(blocks(disconnected).nth(1)).toHaveText(initial[1])
    await expect(blocks(owner).nth(2)).toHaveText(initial[2])
    expected[2] += "-TEST-local"
    await expect(blocks(disconnected).nth(2)).toHaveText(expected[2])
    await expect(disconnected.locator("button[data-status]")).not.toHaveAttribute("data-status", /^(saved|live)$/)
    await shots("offline")
  } finally {
    await disconnected.context().setOffline(false)
  }
  await measure("reconnect", async () => {
    await expect.poll(views).toEqual(people.map(() => expected))
    await expect(disconnected.locator("button[data-status]")).toHaveAttribute("data-status", "saved")
  })
  await Promise.all(people.map(p => p.page.reload()))
  await expect.poll(views).toEqual(people.map(() => expected))
  for (const view of await views()) expect([...view[0]].sort()).toEqual(characters)
  await shots("reloaded")
  await measure("revoke", async () => {
    const target = new URLSearchParams({ subject_type: "user", subject: people[3].id, level: "write" })
    const removed = await owner.request.delete(url("/grants") + "&" + target)
    expect(removed.ok()).toBe(true)
    const denied = disconnected.getByText(/document access denied/i)
    await Promise.all([
      expect(denied).toBeVisible({ timeout: 5000 }),
      disconnected.request.get(url("/document")).then(r => expect([403, 404]).toContain(r.status())),
    ])
    await expect(editor(disconnected)).toHaveCount(0)
    await expect(editor(owner)).toBeEditable()
  })
  await shots("revoked")
})

for (const { application, label } of APPLICATIONS) {
  test(label + " passes editing through four people without losing work", async ({ scenario }, info) => {
    const { people, ws, id, measure, shots } = scenario
    const doc = new NativePage(ws, id, application)
    const owner = people[0].page
    await initializeNative(owner.request, doc)
    const sessions = await Promise.all(people.map(async ({ page }) => {
      const [response] = await Promise.all([
        page.waitForResponse(r => new URL(r.url()).pathname.endsWith("/craft/sessions") && r.status() === 201),
        page.goto(doc.editorPath),
      ])
      const { session_token: token, session_id: sessionId } = await response.json()
      await expect(await lockControls(page)).toContainText("View only")
      return { token, sessionId }
    }))
    const markers: string[] = []
    let previous: number[] | undefined
    const read = async (person: Person, index: number) => {
      const head = await doc.document(person.page.request, sessions[index])
      return testContent(person.page, application, Buffer.from(head.bytes, "base64"))
    }
    for (const [i, writer] of people.entries()) {
      await measure("take-" + i, async () => {
        if (i === 0) {
          await (await lockButton(owner, "Edit")).click()
        } else {
          await (await lockButton(writer.page, "Ask to take over")).click()
          await (await lockButton(people[i - 1].page, "Hand over to " + writer.name)).click()
        }
        await Promise.all(people.map(async ({ page }, j) => {
          const bar = await lockControls(page)
          if (j === i) {
            await expect(bar.getByRole("button", { name: "Stop editing" })).toBeVisible()
          } else {
            await expect(bar).toContainText(writer.name + " is editing")
            await expect(bar.getByRole("button", { name: "Ask to take over" })).toBeVisible()
          }
          const lease = await doc.lease(page.request, sessions[j])
          expect(lease.holder?.actor_id).toBe("user:" + writer.id)
          expect(lease.can_write).toBe(i === j)
        }))
      })
      await shots("holder-" + i)
      await measure("save-" + i, async () => {
        await expect(writer.page.getByRole("status").filter({ hasText: "Ready to edit" }).first()).toBeVisible()
        const frame = await frameOf(writer.page, application)
        const position = application === "wordcraft" ? { x: 678, y: 324 } : { x: 54, y: 240 }
        await frame.locator("canvas").first().click({ position })
        const before = await documentPixels(writer.page, application)
        if (previous) {
          // Compare the recipient's rendered document before they type anything.
          await writer.page.screenshot({ path: info.outputPath("received-" + i + ".png") })
          expect(pixelDifference(previous, before), "Recipient sees the previous writer's canvas").toBeLessThan(20)
        }
        const marker = "TEST" + (i + 1)
        await typeMarker(writer.page, frame, application, marker, i + 1)
        markers.push(marker)
        await expect.poll(() => read(writer, i)).toEqual(markers)
        previous = await documentPixels(writer.page, application)
        expect(pixelDifference(before, previous), "Marker changed the rendered document").toBeGreaterThan(40)
        await writer.page.screenshot({ path: info.outputPath("written-" + i + ".png") })
      })
    }
    await (await lockButton(people[3].page, "Stop editing")).click()
    await Promise.all(people.map(async (person, i) => {
      await expect(await lockControls(person.page)).toContainText("View only")
      expect(await read(person, i)).toEqual(markers)
    }))
    await shots("released")
  })
}


// Put every writer at the same origin. Compare dark text pixels in the document,
// excluding the ribbon and formula bar. Blurring hides the blinking insertion caret.
async function documentPixels(page: Page, app: "wordcraft" | "gridcraft") {
  const frame = await frameOf(page, app)
  await page.keyboard.press("Control+Home")
  await frame.evaluate(() => {
    if (document.activeElement instanceof HTMLElement) document.activeElement.blur()
  })
  const canvas = frame.locator("canvas").first()
  const box = await canvas.boundingBox()
  if (!box || box.height < 400) throw new Error("Missing document canvas")
  const clip = { x: box.x, y: box.y + 220, width: Math.floor(box.width), height: Math.floor(box.height) - 220 }
  const image = await page.screenshot({ clip, animations: "disabled", scale: "css" })
  const pixels = await page.evaluate(async encoded => {
    const img = new Image()
    img.src = "data:image/png;base64," + encoded
    await img.decode()
    const canvas = document.createElement("canvas")
    canvas.width = img.width
    canvas.height = img.height
    const ctx = canvas.getContext("2d")!
    ctx.drawImage(img, 0, 0)
    const rgba = ctx.getImageData(0, 0, img.width, img.height).data
    const ink: number[] = []
    for (let i = 0; i < rgba.length; i += 4) {
      if (Math.max(rgba[i], rgba[i + 1], rgba[i + 2]) < 140) ink.push(i / 4)
    }
    return ink
  }, image.toString("base64"))
  await canvas.click({ position: app === "wordcraft" ? { x: 678, y: 324 } : { x: 54, y: 240 } })
  return pixels
}

function pixelDifference(a: number[], b: number[]) {
  const left = new Set(a)
  let count = 0
  for (const pixel of b) if (!left.delete(pixel)) count++
  return count + left.size
}
