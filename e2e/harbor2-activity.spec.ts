import { test, expect, type Page } from "@playwright/test"

// Harbor 2 acceptance for Activity (#3389), kept current with Harbor 4: one
// quiet list of work and changes in the shared SecondaryPanel layout, the
// detail under the row, the empty state, Spend and the palette. Runs against a
// deployed environment with seeded activity.

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

async function seed(page: Page) {
  await page.addInitScript((e) => {
    for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v)
  }, PINNED)
}

const list = (page: Page) => page.locator("[data-slot=activity-quiet-list]")
const lastCrumb = (page: Page) => page.locator("[data-slot=sub-bar-crumb]").last()

// Harbor 4 replaced the table and the right-side Peek with quiet rows whose
// detail opens under the row (e2e/harbor4/activity-audit.spec.ts walks that
// flow); the checks below are the Harbor 2 contracts that still hold, said in
// the new shape. Column sets per width, the routine-run Peek (RT-07) and the
// Peek's widths are gone with the table and the Peek.

test.describe("desktop", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("/activity?run=<id> opens that row's detail, Esc closes it, URL drops run", async ({ page }) => {
    await seed(page)
    // A run id from the chain index the page itself reads. The first row of
    // the list may be a change (that one is written as ?entry=), and the run
    // may sit outside the default range, so the id is not taken from a row.
    const chains = page.waitForResponse((r) => /\/api\/v1\/chains\?/.test(r.url()) && r.ok())
    await page.goto("/activity")
    const { chains: all } = (await (await chains).json()) as { chains: { origin: string }[] }
    test.skip(all.length === 0, "needs at least one recorded run")
    const id = all[0].origin
    await page.goto(`/activity?run=${id}`)
    const row = list(page).locator(`[data-row-id="${id}"] [data-slot=quiet-row] > button`)
    await expect(row).toHaveAttribute("aria-expanded", "true")
    await expect(list(page).getByTestId("activity-row-detail")).toHaveCount(1)
    await expect(page.locator("[data-slot=peek]")).toHaveCount(0)
    await page.keyboard.press("Escape")
    await expect(list(page).getByTestId("activity-row-detail")).toHaveCount(0)
    await expect(page).not.toHaveURL(/run=/)
  })

  test("key 1–4 switch views", async ({ page }) => {
    await seed(page)
    await page.goto("/activity")
    await expect(page.getByTestId("activity-summary")).toBeVisible()
    await page.keyboard.press("4")
    await expect(lastCrumb(page)).toHaveText("Could not finish")
    await expect(page).toHaveURL(/view=failed/)
    await page.keyboard.press("1")
    await expect(lastCrumb(page)).toHaveText("Everything")
  })

  test("old links land on the list", async ({ page }) => {
    await seed(page)
    await page.goto("/activity?status=failed")
    await expect(lastCrumb(page)).toHaveText("Could not finish")
    await page.goto("/activity?lens=agents")
    await expect(page).toHaveURL(/group=who/)
  })

  test("empty workspace shows No activity yet", async ({ page }) => {
    await seed(page)
    await page.route("**/api/v1/chains?**", (r) => r.fulfill({ json: { chains: [], has_more: false, has_unrecorded_runs: false } }))
    await page.route("**/api/v1/journal?**", (r) => r.fulfill({ json: { entries: [], next_cursor: null } }))
    // The live stream replays the newest changes to a fresh client; an empty
    // workspace has none to replay.
    await page.route("**/api/v1/journal/stream?**", (r) => r.fulfill({ status: 200, contentType: "text/event-stream", body: ": empty\n\n" }))
    await page.goto("/activity")
    await expect(page.getByText("No activity yet")).toBeVisible()
    await expect(page.getByText("crewship activity")).toBeVisible()
  })
})

test.describe("phone", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test("390 a row opens its detail under it, no Peek, no sideways scroll", async ({ page }) => {
    await seed(page)
    await page.goto("/activity")
    await expect(page.getByTestId("activity-summary")).toBeVisible()
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    test.skip((await rows.count()) === 0, "needs recorded activity in the last 7 days")
    await rows.first().click()
    await expect(rows.first()).toHaveAttribute("aria-expanded", "true")
    await expect(list(page).getByTestId("activity-row-detail")).toBeVisible()
    await expect(page.locator("[data-slot=peek]")).toHaveCount(0)
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
  })
})

// ACT-01…ACT-05 (#3486). The data a check needs is served by page.route, so
// each runs on any seeded workspace; the live stream is answered empty so it
// replays nothing over the routed rows.
const DAY = 86_400_000
const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString()
const yesterdayAt = (h: number) => {
  const d = new Date()
  d.setDate(d.getDate() - 1)
  d.setHours(h, 0, 0, 0)
  return d.toISOString()
}
function chainRow(origin: string, msAgo: number) {
  return {
    origin,
    started_by_kind: "schedule",
    started_by: "nightly",
    runs: 1,
    max_chain_depth: 0,
    failed_runs: 0,
    failed: false,
    first_activity: iso(msAgo),
    last_activity: iso(msAgo - 60_000),
    duration_ms: 42_000,
    issue_count: 0,
    agent_count: 0,
    routine_slug: "e2e-routine",
  }
}
async function routeFeed(page: Page, chains: unknown[], entries: unknown[]) {
  await page.route("**/api/v1/chains?**", (r) => r.fulfill({ json: { chains, has_more: false, has_unrecorded_runs: false } }))
  await page.route("**/api/v1/journal?**", (r) => r.fulfill({ json: { entries, next_cursor: null } }))
  await page.route("**/api/v1/journal/stream?**", (r) => r.fulfill({ status: 200, contentType: "text/event-stream", body: ": empty\n\n" }))
}

test.describe("finish (#3486)", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("ACT-01 a run page keeps exactly one h1 while it loads and after", async ({ page }) => {
    await seed(page)
    const chains = page.waitForResponse((r) => /\/api\/v1\/chains\?/.test(r.url()) && r.ok())
    await page.goto("/activity")
    const { chains: list } = (await (await chains).json()) as { chains: { origin: string }[] }
    test.skip(list.length === 0, "needs at least one recorded run")
    await page.goto(`/activity?walk=workflow:${list[0].origin}`)
    await expect(page.locator("h1")).toHaveCount(1)
    await page.waitForLoadState("networkidle")
    await expect(page.locator("h1")).toHaveCount(1)
  })

  test("ACT-01 a record page keeps exactly one h1", async ({ page }) => {
    await seed(page)
    await routeFeed(page, [], [
      { id: "e2e-e1", workspace_id: "ws", ts: iso(30 * 60_000), entry_type: "mission.status_change", severity: "info", actor_type: "user", summary: "E2E moved to In review", payload: { from: "In progress", to: "In review" } },
    ])
    await page.goto("/activity?entry=e2e-e1")
    await list(page).getByTestId("activity-row-detail").getByRole("button", { name: "Open full record" }).click()
    await expect(page.locator("h1")).toHaveCount(1)
  })

  test("ACT-02 ?run= outside the range widens the range and lists the run", async ({ page }) => {
    await seed(page)
    await routeFeed(page, [chainRow("run_e2e_old", 10 * DAY)], [])
    await page.goto("/activity?run=run_e2e_old")
    const row = list(page).locator('[data-row-id="run_e2e_old"]')
    await expect(row.locator("[data-slot=quiet-row] > button")).toHaveAttribute("aria-expanded", "true")
    await expect(page).toHaveURL(/range=30d/)
    await page.keyboard.press("Escape")
    await expect(row).toBeVisible()
    await expect(row.locator("[data-slot=quiet-row] > button")).toHaveAttribute("aria-expanded", "false")
  })

  test("ACT-03 three updates to one issue on one day are one story row with its steps under it", async ({ page }) => {
    await seed(page)
    const upd = (id: string, h: number, from: string, to: string) => ({
      id, workspace_id: "ws", ts: yesterdayAt(h), entry_type: "mission.status_change", severity: "info", actor_type: "user",
      summary: `E2E-1 moved to ${to}`, mission_id: "e2e-m1", payload: { from, to, identifier: "E2E-1" },
    })
    await routeFeed(page, [], [upd("s3", 11, "In progress", "In review"), upd("s2", 10, "Todo", "In progress"), upd("s1", 9, "Backlog", "Todo")])
    await page.goto("/activity")
    const row = list(page).locator("[data-slot=quiet-row] > button").filter({ hasText: "3 updates" })
    await expect(row).toHaveCount(1)
    await expect(row).toContainText("Todo → In progress → In review")
    await row.click()
    const detail = list(page).getByTestId("activity-row-detail")
    await expect(detail).toContainText("3 updates about one issue")
    await expect(detail.getByRole("button", { name: /Status changed/ })).toHaveCount(3)
  })

  test("ACT-04 Spend: one h1, the KPI row, by crew, most expensive work, the note; no budget", async ({ page }) => {
    await seed(page)
    await page.goto("/activity?mode=spend")
    await expect(page.locator("h1")).toHaveCount(1)
    await expect(page.getByRole("heading", { level: 1, name: "Spend" })).toBeVisible()
    const month = new Date().toLocaleDateString("en-GB", { month: "long" })
    for (const label of ["Spend · 24 h", `Spend · ${month}`, "Model calls · 24 h", "Most expensive"]) {
      await expect(page.locator("[data-kpi]").filter({ hasText: label })).toBeVisible()
    }
    await expect(page.getByRole("heading", { name: `By crew · ${month}` })).toBeVisible()
    await expect(page.getByRole("heading", { name: "Most expensive work · 24 h" })).toBeVisible()
    await expect(page.getByText("Admins only. On subscription plans the cost is an estimate, not money spent.")).toBeVisible()
    await expect(page.getByText(/budget/i)).toHaveCount(0)
    await expect(page.getByRole("combobox")).toHaveCount(0)
  })

  test("ACT-05 the palette goes straight to Activity, never to /journal", async ({ page }) => {
    await seed(page)
    await page.goto("/activity")
    const input = page.getByRole("combobox").filter({ visible: true })
    await expect(async () => {
      await page.keyboard.press("ControlOrMeta+k")
      await expect(input.first()).toBeVisible({ timeout: 1_000 })
    }).toPass({ timeout: 10_000 })
    await expect(page.locator("[cmdk-item]").first()).toBeVisible()
    await expect(page.locator("[cmdk-item][data-href^='/journal']")).toHaveCount(0)
    await page.locator("[cmdk-item][data-href='/activity?what=work']").click()
    await expect(page).toHaveURL(/\/activity\?what=work/)
  })

  test("ACT-05 a slug in an Activity link narrows the list to that agent", async ({ page }) => {
    await seed(page)
    // Activity resolves slugs through the journal lookup (useJournalLookup);
    // it never reads the agent directory, so the agent comes from there.
    const lookup = page.waitForResponse((r) => /\/api\/v1\/journal\/lookup\?/.test(r.url()) && r.ok())
    await page.goto("/activity")
    const { agents } = (await (await lookup).json()) as { agents: { id: string; slug: string }[] }
    // A slug two agents share (in different crews) cannot name one of them.
    const agent = agents.find((a) => a.slug && agents.filter((b) => b.slug === a.slug).length === 1)
    test.skip(!agent, "needs an agent with a unique slug")
    await page.goto(`/activity?agent=${encodeURIComponent(agent!.slug)}`)
    await expect(page).toHaveURL(new RegExp(`agent=${agent!.id}`))
  })
})

test.describe("finish (#3486) phone", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test("ACT-04 Spend KPIs sit 2 × 2 and the page does not scroll sideways", async ({ page }) => {
    await seed(page)
    await page.goto("/activity?mode=spend")
    const kpis = page.locator("[data-kpi]")
    await expect(kpis).toHaveCount(4)
    const [a, b, c] = await Promise.all([0, 1, 2].map(async (i) => (await kpis.nth(i).boundingBox())!))
    expect(Math.round(a.y)).toBe(Math.round(b.y))
    expect(c.y).toBeGreaterThan(a.y)
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
  })
})

test.describe("finish (#3486) facets", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("ACT-06 Filter opens the facets inside the panel, not a popover", async ({ page }) => {
    await seed(page)
    await page.goto("/activity")
    const panel = page.locator("[data-slot=secondary-panel][data-panel-id=activity]")
    await panel.getByRole("button", { name: /^Filter/ }).click()
    const block = panel.getByRole("group", { name: "Filter activity" })
    await expect(block).toBeVisible()
    await expect(page.locator("[data-slot=popover-content]")).toHaveCount(0)
    await expect(block.getByRole("button", { name: /^What/ })).toBeVisible()
    await page.keyboard.press("Escape")
    await expect(block).toBeHidden()
  })
})
