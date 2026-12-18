import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Activity and Settings › Audit log on a real server
// with real data (no fixtures): one quiet list whose rows open their detail
// UNDER the row (no right-side Peek), the time strip above it, Activity's
// time picker on both pages, no h1 repeating the crumb, and every crumb a
// working link. Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/activity-audit.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

test.use({ viewport: { width: 1440, height: 900 } })

async function seed(page: Page) {
  await page.addInitScript((e) => {
    for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v)
  }, PINNED)
}

/** Console errors and failed same-origin API calls while the test runs. */
function watchErrors(page: Page): string[] {
  const errors: string[] = []
  page.on("console", (msg) => { if (msg.type() === "error") errors.push(msg.text()) })
  page.on("response", (res) => {
    const url = new URL(res.url())
    if (url.pathname.startsWith("/api/") && res.status() >= 500) errors.push(`${res.status()} ${url.pathname}`)
  })
  return errors
}

const panel = (page: Page) => page.locator("[data-slot=secondary-panel]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")
const list = (page: Page) => page.locator("[data-slot=activity-quiet-list]")

test.describe("Harbor 4 Activity", () => {
  test("one quiet list: the detail opens under the row, the strip narrows the time, crumbs lead back", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/activity")
    await expect(page.getByTestId("activity-summary")).toBeVisible()

    // No h1 in the content repeating the crumb; the path is Activity › Everything.
    await expect(page.locator("main[aria-label=Activity] h1")).toHaveCount(0)
    await expect(crumbs(page).last()).toHaveText("Everything")
    await expect(page.locator("[data-slot=area-crumb-link]")).toHaveAttribute("href", "/activity")

    // The panel: the views' card, What, Ledgers; icons neutral.
    await expect(panel(page).getByRole("tablist", { name: "Activity" })).toBeVisible()
    for (const name of ["What", "Ledgers"]) await expect(panel(page).getByRole("list", { name })).toBeVisible()

    // The time strip and Activity's time picker.
    await expect(page.getByTestId("activity-histogram")).toBeVisible()
    await expect(page.getByRole("group", { name: "Time range" })).toBeVisible()

    // A row opens its detail under it, one at a time; no Peek.
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    await rows.first().waitFor({ timeout: 10_000 }).catch(() => {})
    test.skip((await rows.count()) === 0, "environment prerequisite: no activity in the last 7 days")
    await rows.first().click()
    await expect(rows.first()).toHaveAttribute("aria-expanded", "true")
    const detail = list(page).getByTestId("activity-row-detail")
    await expect(detail).toHaveCount(1)
    await expect(page.locator("[data-slot=peek]")).toHaveCount(0)
    await expect(page).toHaveURL(/[?&](run|entry)=/)
    // The same row again closes it.
    await rows.first().click()
    await expect(detail).toHaveCount(0)

    // A view in the panel narrows the list and names the last crumb.
    await panel(page).getByRole("tablist", { name: "Activity" }).getByText("Could not finish").click()
    await expect(crumbs(page).last()).toHaveText("Could not finish")
    // The area crumb goes back to the first list.
    await page.locator("[data-slot=area-crumb-link]").click()
    await expect(crumbs(page).last()).toHaveText("Everything")

    // Drag across the strip narrows the range; "Back to …" returns.
    const strip = page.getByTestId("activity-histogram").getByRole("application")
    const box = (await strip.boundingBox())!
    await page.mouse.move(box.x + box.width * 0.55, box.y + box.height / 2)
    await page.mouse.down()
    await page.mouse.move(box.x + box.width * 0.75, box.y + box.height / 2, { steps: 6 })
    await page.mouse.up()
    await expect(page).toHaveURL(/range=custom/)
    await page.getByRole("button", { name: /^Back to last 7 days/ }).click()
    await expect(page).not.toHaveURL(/range=custom/)
    expect(errors).toEqual([])
  })

  test("a run opens as its own page and the crumb leads back to the list", async ({ page }) => {
    await seed(page)
    await page.goto("/activity?what=work&range=30d")
    await expect(page.getByTestId("activity-summary")).toBeVisible()
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    await rows.first().waitFor({ timeout: 10_000 }).catch(() => {})
    test.skip((await rows.count()) === 0, "environment prerequisite: no runs in the last 7 days")
    await rows.first().click()
    const open = list(page).getByTestId("activity-row-detail").getByRole("button", { name: /^Open (run|work)$/ })
    await open.click()
    await expect(page).toHaveURL(/walk=/)
    await expect(crumbs(page)).toHaveCount(2)
    await crumbs(page).first().click()
    await expect(page.getByTestId("activity-summary")).toBeVisible()
  })
})

test.describe("Harbor 4 Audit log", () => {
  test("the same rows, strip and time picker; the check sits in the summary line", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/settings/audit")
    const head = page.locator("[data-slot=audit-events-head]")
    await expect(head).toBeVisible()
    await expect(head.locator("[data-slot=journal-integrity]")).toBeVisible()
    await expect(head.getByRole("button", { name: "Check now" })).toBeVisible()
    // No section head repeating "Settings / Audit log", no display switches.
    await expect(page.locator("[data-slot=drill-head]")).toHaveCount(0)
    await expect(head.getByRole("button", { name: "Group repeats" })).toHaveCount(0)
    await expect(page.locator("[data-slot=audit-histogram]")).toBeVisible()

    // Activity's time picker.
    const range = page.getByRole("group", { name: "Time range" })
    await range.getByRole("button", { name: /Last 7 days/ }).click()
    await page.getByRole("option", { name: /^Last 30 days/ }).click()
    await expect(page).toHaveURL(/audit_range=30d/)

    const rows = page.locator("[data-slot=settings-card] [data-slot=quiet-row] > button")
    await rows.first().waitFor({ timeout: 10_000 }).catch(() => {})
    test.skip((await rows.count()) === 0, "environment prerequisite: no audit events in the last 30 days")
    await rows.first().click()
    await expect(rows.first()).toHaveAttribute("aria-expanded", "true")
    // A single event shows its record; a folded burst lists its events.
    await expect(page.locator("[data-slot=quiet-row-detail]").first()).toBeVisible()

    // A link to the whole history keeps saying so; it is not turned into a 365-day custom window.
    await page.goto("/settings/audit?audit_range=all")
    await expect(page.getByRole("group", { name: "Time range" }).getByRole("button", { name: /All time/ })).toBeVisible()
    await expect(rows.first()).toBeVisible()

    await head.getByRole("button", { name: "Check now" }).click()
    await expect(head.locator("[data-slot=journal-integrity]")).toHaveAttribute("data-state", /ok|broken|error|running/)
    expect(errors).toEqual([])
  })
})
