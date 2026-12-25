/**
 * pnpm exec playwright test -c playwright.four-people.config.ts
 * Set COLLAB_FOUR_TEST=1, PLAYWRIGHT_BASE_URL (test origin), COLLAB_WORKSPACE_ID
 * and COLLAB_{OWNER,EDITOR1,EDITOR2,EDITOR3}_{EMAIL,PASSWORD}. Use four distinct
 * names in one isolated test workspace (owner + three members without inherited
 * page access), Docs enabled and Word and Sheet open. COLLAB_SCRATCHPAD is optional.
 */
import { test as base, expect, type Page } from "@playwright/test"
import { randomUUID } from "node:crypto"
import { mkdir, writeFile } from "node:fs/promises"
import { loginStorageState } from "./acceptance/prd/auth"
import { APPLICATIONS, NativePage } from "./acceptance/prd/craft-lease/native"
import { lockButton, lockControls } from "./acceptance/prd/craft-session/frame"
import { frameOf, typeMarker } from "./acceptance/prd/drafts-crash/native"
import { sheetCell, wordText } from "./acceptance/prd/craft-proposal/native"

function required(key: string) {
  const value = process.env[key]
  if (!value) throw new Error("Missing " + key)
  return value
}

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
    const origin = new URL(required("PLAYWRIGHT_BASE_URL"))
    if (origin.username || origin.password || origin.pathname !== "/" || origin.search || origin.hash ||
        !(origin.protocol === "https:" || (origin.protocol === "http:" && ["localhost", "127.0.0.1"].includes(origin.hostname)))) {
      throw new Error("Expected an HTTPS test origin or local loopback")
    }
    const accounts = ["OWNER", "EDITOR1", "EDITOR2", "EDITOR3"].map(role => ({
      email: required("COLLAB_" + role + "_EMAIL"),
      password: required("COLLAB_" + role + "_PASSWORD"),
    }))
    expect(new Set(accounts.map(a => a.email.toLowerCase())).size).toBe(4)
    const people: Person[] = []
    try {
      for (const account of accounts) {
        const storageState = await loginStorageState(origin.origin, account)
        const page = await browser.newPage({ baseURL: origin.origin, storageState, viewport: { width: 1440, height: 900 } })
        const { user } = await (await page.request.get("/api/auth/session")).json()
        if (!user?.id || !user.name?.trim() || user.email?.toLowerCase() !== account.email.toLowerCase()) {
          await page.close()
          throw new Error("Expected a named session for the supplied account")
        }
        people.push({ page, id: user.id, name: user.name.trim() })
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
    const slug = "test-four-" + randomUUID()
    const created = await api.post("/api/v1/pages?" + query, {
      data: { name: "TEST " + slug, slug, panels: [], allow_empty: true, created_by_test: true },
    })
    expect(created.status()).toBe(201)
    const { id } = await created.json()
    if (typeof id !== "string" || !id) throw new Error("Missing TEST page id for " + slug)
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
          const removed = await api.delete(url(""))
          expect(removed.ok(), "Cleanup TEST page " + slug + " HTTP " + removed.status()).toBe(true)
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
  const { people, id, url, measure, shots } = scenario
  const owner = people[0].page
  const disconnected = people[3].page
  const initial = ["TEST", "TEST online", "TEST offline", "TEST fourth"]
  const content = initial.map((text, i) => ({
    type: "paragraph", attrs: { id: "p" + (i + 1) }, content: [{ type: "text", text }],
  }))
  const init = await owner.request.post(url("/document/initialize"), {
    data: { id: randomUUID(), schema: 4, page_id: id, body: { type: "doc", content } },
  })
  expect(init.ok()).toBe(true)
  const views = () => Promise.all(people.map(p => blocks(p.page).allTextContents()))
  await measure("presence", async () => {
    await Promise.all(people.map(async ({ page }, i) => {
      await page.goto("/artifacts/" + id)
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
  const tokens = ["abcd", "efgh", "ijkl", "mnop"]
  const expected = [...initial]
  await measure("simultaneous", async () => {
    await Promise.all(people.map(p => position(p.page, 0)))
    await Promise.all(people.map((p, i) => p.page.keyboard.type(tokens[i], { delay: 35 })))
    // Equal text alone can mean four stale views. Check exact multiplicity too.
    await expect.poll(async () => {
      const all = await views()
      const first = all[0][0] ?? ""
      return all.every(v => v[0] === first) ? [...first].sort() : []
    }).toEqual([...(initial[0] + tokens.join(""))].sort())
    expected[0] = (await views())[0][0]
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
  test(label + " passes editing through four people without losing work", async ({ scenario }) => {
    const { people, ws, id, measure, shots } = scenario
    const doc = new NativePage(ws, id, application)
    const owner = people[0].page
    expect(await doc.initialize(owner.request), label + " must be open").toBe(true)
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
    const read = async (person: Person, index: number) => {
      const head = await doc.document(person.page.request, sessions[index])
      const data = JSON.parse(Buffer.from(head.bytes, "base64").toString("utf8"))
      if (application === "wordcraft") return wordText(data).split("\n").filter(Boolean)
      return markers.map((_, row) => sheetCell(data, row, 0))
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
        const marker = "TEST" + (i + 1)
        await typeMarker(writer.page, frame, application, marker, i + 1)
        markers.push(marker)
        await expect.poll(() => read(writer, i)).toEqual(markers)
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
