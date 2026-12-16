import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Calendar on a real server with real data (no
// fixtures): no h1 repeating the path, the panel filters the calendar (views,
// kinds, routines, crews, agents) and every crumb is a working link, a date
// opens in place (a popover on its chip in Week, the detail under its row in
// Agenda) with its actions there, never a side peek.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4-calendar.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

async function seed(page: Page) {
  await page.addInitScript((e) => {
    for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v)
  }, PINNED)
}

function watchErrors(page: Page): string[] {
  const errors: string[] = []
  page.on("console", (msg) => { if (msg.type() === "error") errors.push(msg.text()) })
  page.on("response", (res) => {
    const url = new URL(res.url())
    if (url.pathname.startsWith("/api/") && res.status() >= 500) errors.push(`${res.status()} ${url.pathname}`)
  })
  return errors
}

async function api<T = unknown>(page: Page, method: string, path: string, body?: unknown): Promise<{ status: number; json: T }> {
  return page.evaluate(
    async ({ method, path, body }) => {
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const res = await fetch(path, { method, headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined })
      return { status: res.status, json: await res.json().catch(() => null) }
    },
    { method, path, body },
  ) as Promise<{ status: number; json: T }>
}

/** Two one-time starts (tomorrow 10:00, the day after 11:00) of the first routine that takes one; cancelled at the end. */
async function planStarts(page: Page) {
  const ws = (await api<{ id: string }[]>(page, "GET", "/api/v1/workspaces")).json[0].id
  const base = `/api/v1/workspaces/${encodeURIComponent(ws)}`
  const routines = (await api<{ slug: string; name: string; status?: string }[]>(page, "GET", `${base}/pipelines`)).json ?? []
  const day = (d: number, h: number) => {
    const t = new Date()
    return new Date(t.getFullYear(), t.getMonth(), t.getDate() + d, h, 0).toISOString()
  }
  for (const r of routines) {
    const a = await api<{ pending_id?: string }>(page, "POST", `${base}/pipelines/${encodeURIComponent(r.slug)}/run`, { fire_at: day(1, 10), inputs: {} })
    if (!a.json?.pending_id) continue
    const b = await api<{ pending_id?: string }>(page, "POST", `${base}/pipelines/${encodeURIComponent(r.slug)}/run`, { fire_at: day(2, 11), inputs: {} })
    return { base, routine: r, pending: [a.json.pending_id, b.json?.pending_id].filter(Boolean) as string[] }
  }
  return null
}

const panel = (page: Page) => page.locator("[data-slot=secondary-panel]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")
const summary = (page: Page) => page.getByTestId("calendar-summary")

test.describe("Harbor 4 Calendar", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("week popover → agenda detail under the row → panel filters as crumbs → back by the crumbs", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/calendar?view=week")
    await expect(summary(page)).toContainText(/\d+ dates?/)
    const plan = await planStarts(page)
    test.skip(!plan, "environment prerequisite: no routine takes a one-time start")
    try {
      await page.reload()
      await expect(summary(page)).toContainText(/\d+ dates?/)
      // No h1 over the calendar repeating the path (rule 1).
      await expect(page.locator("main h1")).toHaveCount(0)

      // Workspace in the panel: the path says it, once.
      await panel(page).getByText("Workspace", { exact: true }).click()
      await expect(crumbs(page).last()).toHaveText("Workspace")

      // Week: a chip opens its detail in a popover on the chip; Escape closes it.
      const chips = page.locator("main [data-calendar-item]")
      await chips.first().click()
      const pop = page.getByTestId("calendar-item-popover")
      await expect(pop).toBeVisible()
      await expect(pop.getByRole("link", { name: /Open (routine|run)|Decide/ }).first()).toBeVisible()
      await expect(page.locator("[data-slot=peek]")).toHaveCount(0)
      await page.keyboard.press("Escape")
      await expect(pop).toHaveCount(0)

      // Agenda: quiet rows, the detail under the row, one at a time.
      await page.getByRole("button", { name: "Agenda", exact: true }).click()
      await expect(page).toHaveURL(/[?&]view=agenda/)
      const rows = page.locator("main [data-slot=quiet-row] > button")
      await expect(rows.first()).toBeVisible()
      await rows.first().click()
      await expect(rows.first()).toHaveAttribute("aria-expanded", "true")
      const detail = page.locator("main [data-slot=quiet-row-detail]")
      await expect(detail).toHaveCount(1)
      await expect(detail.getByRole("link", { name: /Open (routine|run)|Decide/ }).first()).toBeVisible()

      // Kinds in the panel narrow the calendar and become the last crumb.
      await panel(page).getByText("Repeating starts", { exact: true }).click()
      await expect(page).toHaveURL(/[?&]kind=planned/)
      await expect(crumbs(page).last()).toHaveText("Repeating starts")
      await panel(page).getByText("Repeating starts", { exact: true }).click()
      await expect(page).not.toHaveURL(/[?&]kind=/)

      // A routine in the panel: Calendar › Workspace › routine; the Workspace crumb leads back.
      const firstRoutine = panel(page).locator("[data-calendar-routine]").first()
      test.skip((await firstRoutine.count()) === 0, "environment prerequisite: no routines with dates")
      const name = (await firstRoutine.getAttribute("data-calendar-routine-name"))!
      await firstRoutine.click()
      await expect(page).toHaveURL(/[?&]routine=/)
      await expect(crumbs(page).last()).toHaveText(name)
      await crumbs(page).filter({ hasText: "Workspace" }).click()
      await expect(page).not.toHaveURL(/[?&]routine=/)
      await expect(crumbs(page).last()).toHaveText("Workspace")

      // The top bar's Calendar is the first list again.
      await page.locator("[data-slot=area-crumb-link]").click()
      await expect(page).toHaveURL(/\/calendar$/)

      // Open routine from a date, then Routines leads back to the next dates.
      await page.getByRole("button", { name: "Agenda", exact: true }).click()
      await rows.first().click()
      await detail.getByRole("link", { name: "Open routine" }).first().click()
      await expect(page).toHaveURL(/\/routines\?slug=/)
      await page.goto("/routines")
      await page.getByTestId("routines-calendar-link").click()
      await expect(page).toHaveURL(/\/calendar\?view=agenda/)
      await expect(summary(page)).toBeVisible()

      // Cancel start from the date itself, in place: the calendar follows.
      await page.goto("/calendar?view=agenda")
      await panel(page).getByText("Workspace", { exact: true }).click()
      await panel(page).locator(`[data-calendar-routine="${plan!.routine.slug}"]`).click()
      await panel(page).getByText("One-time starts", { exact: true }).click()
      await expect(summary(page)).toHaveText(/^2 dates/)
      await rows.last().click()
      await detail.getByRole("button", { name: "Cancel start" }).click()
      await page.getByRole("alertdialog").getByRole("button", { name: "Cancel start" }).click()
      await expect(summary(page)).toHaveText(/^1 date$/)
      plan!.pending.pop()

      expect(errors).toEqual([])
    } finally {
      for (const id of plan!.pending) await api(page, "POST", `${plan!.base}/pipelines/pending/${encodeURIComponent(id)}/cancel`)
    }
  })

  test.describe("phone", () => {
    test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

    test("opens on Agenda, a row's detail is under it, and nothing scrolls sideways", async ({ page }) => {
      const errors = watchErrors(page)
      await seed(page)
      await page.goto("/calendar")
      await expect(page.getByRole("button", { name: "Agenda", exact: true })).toHaveAttribute("aria-pressed", "true")
      const plan = await planStarts(page)
      test.skip(!plan, "environment prerequisite: no routine takes a one-time start")
      try {
        await page.reload()
        await page.getByTestId("secondary-panel-button").click()
        await page.getByText("Workspace", { exact: true }).click()
        const rows = page.locator("main [data-slot=quiet-row] > button")
        await expect(rows.first()).toBeVisible()
        await rows.first().click()
        await expect(page.locator("main [data-slot=quiet-row-detail]")).toHaveCount(1)
        await expect(page.locator("main [data-slot=quiet-row-detail]").getByRole("link", { name: /Open (routine|run)|Decide/ }).first()).toBeVisible()
        const [scroll, client] = await page.evaluate(() => [document.documentElement.scrollWidth, document.documentElement.clientWidth])
        expect(scroll).toBeLessThanOrEqual(client)
        await page.getByTestId("secondary-panel-button").click()
        await expect(page.getByText("Repeating starts", { exact: true })).toBeVisible()
        expect(errors).toEqual([])
      } finally {
        for (const id of plan!.pending) await api(page, "POST", `${plan!.base}/pipelines/pending/${encodeURIComponent(id)}/cancel`)
      }
    })
  })
})
