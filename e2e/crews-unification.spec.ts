import { test, expect } from "./fixtures/auth"
import type { Page } from "@playwright/test"

// /crews is the one place crews and agents live (Harbor 2, #3398): the old
// /agents entry point redirects here keeping its query, a crew and an agent
// are pages of /crews selected by ?crew= / ?agent=, each with its tab set,
// and the dock under them is the crew container's Terminal and Files.

test.use({ viewport: { width: 1440, height: 1000 } })

async function firstCrew(page: Page): Promise<string | null> {
  await page.goto("/crews")
  const row = page.locator("[data-crew-row]").first()
  if (!(await row.waitFor({ state: "visible", timeout: 10_000 }).then(() => true, () => false))) return null
  return row.getAttribute("data-crew-row")
}

test.describe("Crews unification", () => {
  test("legacy /agents redirects to /crews", async ({ page }) => {
    await page.goto("/agents")
    await page.waitForURL(/\/crews(\?|$)/, { timeout: 10_000 })
  })

  test("legacy /agents?agent=<slug> keeps the agent", async ({ page }) => {
    await page.goto("/agents?agent=some-agent")
    await page.waitForURL(/\/crews\?agent=some-agent/, { timeout: 10_000 })
  })

  // Harbor 4: /crews opens the list of crews (no crew opened for you); the
  // open crew and agent are panel levels whose rows are the sections on a
  // desktop (the content's tabs are phone-only).
  test("/crews shows the panel and the list of crews, not a catalogue", async ({ page }) => {
    const crew = await firstCrew(page)
    test.skip(!crew, "no seeded crews")
    await expect(page.locator("[data-slot=secondary-panel][data-panel-id=crews]")).toBeVisible()
    await expect(page.getByTestId("crews-root-list")).toBeVisible()
    await expect(page).not.toHaveURL(/[?&]crew=/)
  })

  test("opening a crew from the list lands on Overview", async ({ page }) => {
    const crew = await firstCrew(page)
    test.skip(!crew, "no seeded crews")
    const rows = page.getByTestId("crews-root-list").locator("[data-slot=quiet-row]").filter({ has: page.locator("[data-crew-row]") })
    const target = (await rows.count()) > 1 ? rows.nth(1) : rows.first()
    const slug = (await target.locator("[data-crew-row]").getAttribute("data-crew-row"))!
    await target.getByRole("button", { expanded: false }).click()
    await target.locator("[data-slot=quiet-row-detail]").getByRole("button", { name: /^Open / }).click()
    await expect(page).toHaveURL(new RegExp(`crew=${slug}`))
    await expect(page.getByTestId("crews-level-overview")).toHaveAttribute("aria-pressed", "true")
  })

  test("crew level lists its six sections", async ({ page }) => {
    const crew = await firstCrew(page)
    test.skip(!crew, "no seeded crews")
    await page.goto(`/crews?crew=${crew}`)
    for (const id of ["overview", "team", "tools", "env", "memory", "settings"]) {
      await expect(page.locator("[data-crews-level=crew]").getByTestId(`crews-level-${id}`)).toBeVisible()
    }
  })

  test("agent level lists its six sections and a way back to its crew", async ({ page }) => {
    const crew = await firstCrew(page)
    test.skip(!crew, "no seeded crews")
    await page.goto(`/crews?crew=${crew}&tab=team`)
    const row = page.locator("[data-agent-row]").first()
    test.skip(!(await row.waitFor({ state: "visible", timeout: 10_000 }).then(() => true, () => false)), "crew has no agents")
    await row.click()
    await expect(page).toHaveURL(/[?&]agent=/)
    const level = page.locator("[data-crews-level=agent]")
    for (const id of ["overview", "persona", "model", "tools", "memory", "settings"]) {
      await expect(level.getByTestId(`crews-level-${id}`)).toBeVisible()
    }
    await level.getByRole("button", { name: /^Back to / }).click()
    await expect(page).toHaveURL(new RegExp(`crew=${crew}`))
    await expect(page).not.toHaveURL(/[?&]agent=/)
  })

  test("the dock is the crew container's Terminal and Files", async ({ page }) => {
    const crew = await firstCrew(page)
    test.skip(!crew, "no seeded crews")
    await page.goto(`/crews?crew=${crew}`)
    await expect(page.getByRole("tablist", { name: "Bottom panel" }).getByRole("tab")).toHaveText(["Terminal", "Files"])
  })
})
