import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Activity › Ledgers (Technical log, Fleet runs) on a
// real server with real data, OWNER / ADMIN only. Read-only: it opens rows and
// filters, it never allows a host or changes anything.
//   - the path is Activity › <ledger>, Activity a link; no h1 and no tabs in the content
//   - the panel is one level: "‹ Activity" + the ledger's title, then its filters
//   - Technical log: time strip, search line, rows with the raw entry UNDER the row
//   - Fleet runs: numbers, breakdowns, quiet rows with the detail under the row and
//     "Technical log of this run" leading into the log narrowed to that run
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4-ledgers.spec.ts --project=chromium
// E2E_SHOTS=<dir> also saves screenshots of each step there.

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

async function shot(page: Page, name: string) {
  const dir = process.env.E2E_SHOTS
  if (dir) await page.screenshot({ path: `${dir}/${name}.png` })
}

const panel = (page: Page) => page.locator("[data-slot=secondary-panel]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")

test.describe("Harbor 4 Activity › Ledgers", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("Technical log: path, panel level, strip, rows with the entry under the row", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/activity")
    // The way in is the Ledgers row of the Activity panel.
    await panel(page).getByRole("list", { name: "Ledgers" }).getByText("Technical log").click()
    await expect(page).toHaveURL(/section=log/)
    await expect(page.getByTestId("technical-log")).toBeVisible()

    // The path names the ledger once; no tabs, no h1 in the content.
    await expect(crumbs(page).last()).toHaveText("Technical log")
    await expect(page.getByRole("tab")).toHaveCount(0)
    await expect(page.locator('main[aria-label="Technical log"] h1')).toHaveCount(0)
    await expect(page.locator("[data-slot=area-crumb-link]")).toHaveAttribute("href", "/activity")

    // The panel level: ‹ Activity + title, then the filters.
    await expect(panel(page).getByRole("button", { name: "Back to Activity" })).toBeVisible()
    await expect(panel(page).getByRole("heading", { name: "Technical log" })).toBeVisible()
    await expect(panel(page).getByRole("list", { name: "Severity" })).toBeVisible()

    await expect(page.getByTestId("technical-log-histogram")).toBeVisible()
    await expect(page.getByRole("group", { name: "Time range" })).toBeVisible()
    await shot(page, "tl-01-list")

    // Severity from the panel narrows the list (server filter) and lands in the URL.
    await panel(page).getByRole("list", { name: "Severity" }).getByText("Warnings and errors").click()
    await expect(page).toHaveURL(/severity=warn/)
    await shot(page, "tl-02-warn")
    await panel(page).getByRole("list", { name: "Severity" }).getByText("All", { exact: true }).click()
    await expect(page).not.toHaveURL(/severity=/)

    const rows = page.locator("[data-slot=technical-log-row]")
    await page.waitForTimeout(1500)
    test.skip((await rows.count()) === 0, "environment prerequisite: no journal entries in the last 24 hours")

    // Prefer a model call (no secrets in its payload) for the open row.
    const llm = rows.filter({ hasText: "llm.call" })
    const row = (await llm.count()) > 0 ? llm.first() : rows.first()
    await row.click()
    await expect(row).toHaveAttribute("aria-expanded", "true")
    const detail = page.getByTestId("technical-log-detail")
    await expect(detail).toHaveCount(1)
    await expect(detail.getByRole("button", { name: "Copy JSON" })).toBeVisible()
    await shot(page, "tl-03-row-open")

    // "Same entries" narrows by the entry type; the type shows as a chip.
    await detail.getByRole("button", { name: "Same entries" }).click()
    await expect(page).toHaveURL(/q=type%3A|q=type:/)
    await expect(page.getByTestId("technical-log-filters")).toBeVisible()
    await shot(page, "tl-04-same-type")

    // The area crumb (Activity) leads back to the first list.
    await page.locator("[data-slot=area-crumb-link]").click()
    await expect(page).toHaveURL(/\/activity(\?|$)/)
    await expect(page).not.toHaveURL(/section=log/)
    expect(errors).toEqual([])
  })

  test("Fleet runs: numbers, breakdowns, the detail under the row and its technical log", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/activity?section=runs")
    await expect(page.getByTestId("fleet-runs")).toBeVisible()
    await expect(crumbs(page).last()).toHaveText("Fleet runs")
    await expect(page.locator('main[aria-label="Fleet runs"] h1')).toHaveCount(0)
    await expect(panel(page).getByRole("heading", { name: "Fleet runs" })).toBeVisible()
    for (const name of ["Status", "Trigger"]) await expect(panel(page).getByRole("list", { name })).toBeVisible()
    await expect(page.getByTestId("fleet-kpis")).toBeVisible()
    for (const name of ["By trigger", "Top crews", "By model"]) await expect(page.getByRole("region", { name })).toBeVisible()
    await shot(page, "fr-01-list")

    // A status from the panel filters the list.
    await panel(page).getByRole("list", { name: "Status" }).getByText("Completed").click()
    await expect(page).toHaveURL(/run_status=COMPLETED/)
    await panel(page).getByRole("list", { name: "Status" }).getByText("All runs").click()
    await expect(page).not.toHaveURL(/run_status=/)

    const rows = page.getByRole("list", { name: "Runs" }).locator("[data-slot=quiet-row] > button")
    await page.waitForTimeout(1000)
    test.skip((await rows.count()) === 0, "environment prerequisite: no runs")
    await rows.first().click()
    const detail = page.getByTestId("fleet-run-detail")
    await expect(detail).toHaveCount(1)
    await shot(page, "fr-02-row-open")

    await detail.getByRole("button", { name: "Technical log of this run" }).click()
    await expect(page).toHaveURL(/section=log&trace_id=/)
    await expect(page.getByTestId("technical-log")).toBeVisible()
    await page.locator("[data-slot=technical-log-row]").first().waitFor({ timeout: 15_000 }).catch(() => {})
    await page.waitForTimeout(1500)
    await expect(page.getByTestId("technical-log-filters")).toContainText("Run #")
    await shot(page, "fr-03-run-log")
    expect(errors).toEqual([])
  })

  test("phone: the filters open from the content, no sideways scroll", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/activity?section=log")
    await expect(page.getByTestId("technical-log")).toBeVisible()
    await page.waitForTimeout(1000)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    // The top bar names the ledger with the way back to Activity.
    await expect(page.locator("[data-slot=sub-bar-detail-title]")).toHaveText("Technical log")
    await shot(page, "tl-20-phone")
    await page.getByTestId("secondary-panel-button").click()
    await expect(page.getByRole("list", { name: "Severity" })).toBeVisible()
    await page.waitForTimeout(500)
    await shot(page, "tl-21-phone-filters")
    await page.keyboard.press("Escape")

    await page.goto("/activity?section=runs")
    await expect(page.getByTestId("fleet-runs")).toBeVisible()
    await page.waitForTimeout(1000)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await expect(page.locator("[data-slot=sub-bar-detail-title]")).toHaveText("Fleet runs")
    await shot(page, "fr-20-phone")
    await page.locator("[data-slot=sub-bar-back]").click()
    await expect(page).not.toHaveURL(/section=runs/)
    expect(errors).toEqual([])
  })
})
