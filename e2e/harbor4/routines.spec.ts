import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Routines on a real server with real data (no
// fixtures): one quiet list of every routine whose rows open their detail
// UNDER the row, a panel that filters it (views, Records › All runs, folders
// or crews), a routine page whose name is only in the path and whose tabs are
// the panel, a run page under "‹ <routine>", and every crumb a working link.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/routines.spec.ts --project=chromium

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

const panel = (page: Page) => page.locator("[data-slot=secondary-panel]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")
const list = (page: Page) => page.getByTestId("routines-quiet-list")

/** Open the first row's detail once the list has settled (a view change fades the old list out). */
async function openFirstRow(page: Page) {
  const row = list(page).locator("[data-slot=quiet-row] > button").first()
  await expect(async () => {
    if ((await row.getAttribute("aria-expanded")) !== "true") await row.click()
    await expect(row).toHaveAttribute("aria-expanded", "true", { timeout: 1000 })
  }).toPass({ timeout: 10_000 })
  return list(page).getByTestId("routine-row-detail")
}

test.describe("Harbor 4 Routines", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("list → detail under the row → routine → run → crumbs back", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/routines")
    await expect(list(page)).toBeVisible()
    await expect(page.getByTestId("routines-summary")).toContainText(/\d+ routines?/)
    await expect(crumbs(page).last()).toHaveText("All routines")

    // The panel filters the list and does not repeat it.
    const views = panel(page).getByRole("tablist", { name: "Routines" })
    for (const name of ["All routines", "Needs you", "Running now", "Drafts"]) await expect(views.getByText(name)).toBeVisible()
    await expect(panel(page).getByText("All runs")).toBeVisible()

    // A row opens its detail under it, one at a time.
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    test.skip((await rows.count()) === 0, "environment prerequisite: no routines")
    await rows.first().click()
    await expect(rows.first()).toHaveAttribute("aria-expanded", "true")
    const detail = list(page).getByTestId("routine-row-detail")
    await expect(detail).toHaveCount(1)
    await expect(detail.getByRole("button", { name: "Open routine" })).toBeVisible()
    await expect(detail.getByRole("button", { name: "Edit steps" })).toBeVisible()

    // Open routine: the name is the last crumb, not a heading on the page; the panel is its tabs.
    const name = (await rows.first().locator("span.font-medium").first().textContent())!.trim()
    await detail.getByRole("button", { name: "Open routine" }).click()
    await expect(crumbs(page).last()).toHaveText(name)
    await expect(page.getByTestId("routine-page-header").getByRole("heading", { name })).toHaveCount(0)
    const tabs = panel(page).getByRole("group", { name: "Routine" })
    await expect(tabs.getByText("Overview")).toBeVisible()
    await tabs.getByText("Steps").click()
    await expect(page).toHaveURL(/[?&]tab=steps/)
    await tabs.getByText("Overview").click()

    // The routine's runs are one quiet list; Open run under the row opens the run page.
    const runRows = page.getByTestId("routine-runs").locator("[data-slot=quiet-row] > button")
    if ((await runRows.count()) > 0) {
      await runRows.first().click()
      await page.getByTestId("run-row-detail").getByRole("button", { name: "Open run" }).click()
      await expect(page).toHaveURL(/[?&]run=/)
      await expect(crumbs(page).last()).toHaveText(/^Run #/)
      // The panel is "‹ <routine>" + the routine's runs; no "Previous runs" strip, no "Run location" bar.
      await expect(panel(page).getByRole("button", { name: `Back to ${name}` })).toBeVisible()
      await expect(page.getByTestId("run-previous")).toHaveCount(0)
      await expect(page.getByRole("navigation", { name: "Run location" })).toHaveCount(0)
      // The routine's crumb goes back to the routine.
      await crumbs(page).filter({ hasText: name }).click()
      await expect(page).not.toHaveURL(/[?&]run=/)
      await expect(crumbs(page).last()).toHaveText(name)
    }

    // Back to the list through the panel's ‹ Routines.
    await panel(page).getByRole("button", { name: "Back to Routines" }).click()
    await expect(list(page)).toBeVisible()

    // Records › All runs and Drafts: quiet rows, the crumb names the view.
    await panel(page).getByText("All runs").click()
    await expect(crumbs(page).last()).toHaveText("All runs")
    await panel(page).getByRole("tablist", { name: "Routines" }).getByText("Drafts").click()
    await expect(crumbs(page).last()).toHaveText("Drafts")
    // The area crumb leads back to the first list.
    await page.locator("[data-slot=area-crumb-link]").click()
    await expect(crumbs(page).last()).toHaveText("All routines")

    expect(errors).toEqual([])
  })

  test("Move to folder… from a row, the folder filters the list and names the routine's path; select several shows the bar", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/routines")
    await expect(list(page)).toBeVisible()
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    test.skip((await rows.count()) === 0, "environment prerequisite: no routines")
    test.skip((await panel(page).getByRole("button", { name: "New folder" }).count()) === 0, "needs Manager or above")

    // A throwaway folder, so the test does not depend on (or change) the workspace's own.
    const folder = `E2E move ${Date.now().toString(36)}`
    await panel(page).getByRole("button", { name: "New folder" }).click()
    await page.getByLabel("Name").fill(folder)
    await page.getByRole("button", { name: "Create folder" }).click()
    const folderRow = panel(page).getByRole("group", { name: "Folders" }).getByText(folder)
    await expect(folderRow).toBeVisible()

    // Select several: the bar appears, Esc clears it.
    await rows.first().hover()
    await list(page).getByRole("checkbox").first().check()
    await expect(page.getByTestId("routines-selection-bar")).toContainText("1 selected")
    await page.keyboard.press("Escape")
    await expect(page.getByTestId("routines-selection-bar")).toHaveCount(0)

    // Move one routine from its row detail.
    const name = (await rows.first().locator("span.font-medium").first().textContent())!.trim()
    await rows.first().click()
    const detail = list(page).getByTestId("routine-row-detail")
    await detail.getByRole("button", { name: /Move to folder/ }).click()
    await page.getByRole("menuitem", { name: folder }).click()
    await expect(page.getByText(`Moved to ${folder}`)).toBeVisible()

    // The folder filters the list to it; the routine's path carries the folder.
    await folderRow.click()
    await expect(crumbs(page).last()).toHaveText(folder)
    await expect(list(page).locator("[data-slot=quiet-row] > button")).toHaveCount(1)
    await (await openFirstRow(page)).getByRole("button", { name: "Open routine" }).click()
    await expect(crumbs(page)).toHaveText([folder, name])

    // Clean up: back to No folder, then delete the folder.
    await crumbs(page).first().click()
    await expect(crumbs(page).last()).toHaveText(folder)
    await (await openFirstRow(page)).getByRole("button", { name: /Move to folder/ }).click()
    await page.getByRole("menuitem", { name: "No folder" }).click()
    await expect(page.getByText("Taken out of the folder")).toBeVisible()
    await panel(page).getByRole("button", { name: `Options for folder ${folder}`, exact: true }).click()
    await page.getByRole("menuitem", { name: /Delete folder/ }).click()
    await page.getByRole("alertdialog").getByRole("button", { name: "Delete folder" }).click()
    await expect(panel(page).getByText(folder)).toHaveCount(0)

    expect(errors).toEqual([])
  })

  test("phone: the list fits without sideways scroll and the detail opens under the row", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await seed(page)
    await page.goto("/routines")
    await expect(list(page)).toBeVisible()
    const rows = list(page).locator("[data-slot=quiet-row] > button")
    test.skip((await rows.count()) === 0, "environment prerequisite: no routines")
    await rows.first().click()
    await expect(list(page).getByTestId("routine-row-detail")).toBeVisible()
    const { scroll, client } = await page.evaluate(() => ({ scroll: document.documentElement.scrollWidth, client: document.documentElement.clientWidth }))
    expect(scroll).toBeLessThanOrEqual(client)
  })
})
