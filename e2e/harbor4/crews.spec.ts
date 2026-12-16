import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Crews on a real server with real data (no
// fixtures): /crews opens its first list (All crews, no crew opened for you),
// the panel's root filters that list and does not repeat it, a row's detail
// opens under it with Open as the main action, the open crew and the open
// agent are panel levels ("‹ Crews", "‹ <crew>"), every crumb is a working
// link and no page repeats the path as a visible heading.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/crews.spec.ts --project=chromium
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
const list = (page: Page) => page.getByTestId("crews-root-list")
/** Headings a person sees in the content (an sr-only one is 1 px wide). */
const seenH1 = (page: Page) =>
  page.evaluate(() => Array.from(document.querySelectorAll("main h1")).filter((h) => h.getBoundingClientRect().width > 2).length)

test.describe("Harbor 4 Crews", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("All crews → detail under the row → crew level → agent level → back by the crumbs and ‹", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/crews")

    // The first list, not a crew opened for you (rule 7); the path says the view.
    await expect(list(page)).toBeVisible()
    await expect(page).not.toHaveURL(/crew=/)
    await expect(crumbs(page).last()).toHaveText("All crews")
    await expect.poll(() => seenH1(page)).toBe(0)
    // The panel's root filters the list and does not repeat it (rule 1).
    await expect(panel(page).locator("[data-crews-level=root]")).toBeVisible()
    await expect(panel(page).locator("[data-crew-row]")).toHaveCount(0)
    await shot(page, "cr-01-all-crews")

    // A row opens its detail under it, with Open as the main action.
    const firstRow = list(page).locator("[data-slot=quiet-row]").first()
    const crewName = (await firstRow.locator("[data-crew-row]").innerText()).trim()
    await firstRow.getByRole("button", { expanded: false }).click()
    const detail = firstRow.locator("[data-slot=quiet-row-detail]")
    await expect(detail).toBeVisible()
    await expect(page.locator("[data-slot=quiet-row-detail]")).toHaveCount(1)
    await shot(page, "cr-02-detail-under-row")
    await detail.getByRole("button", { name: `Open ${crewName}` }).click()

    // The open crew is a panel level: ‹ Crews + its name, its sections and agents.
    await expect(page).toHaveURL(/crew=/)
    const crewLevel = panel(page).locator("[data-crews-level=crew]")
    await expect(crewLevel.getByRole("heading", { name: crewName })).toBeVisible()
    await expect(crumbs(page).last()).toHaveText(crewName)
    await expect.poll(() => seenH1(page)).toBe(0)
    await expect(page.getByRole("tablist", { name: "Crew sections" })).toBeHidden()
    await shot(page, "cr-03-crew-level")

    // A section from the panel; the crew's crumb then leads back to Overview.
    await crewLevel.getByTestId("crews-level-team").click()
    await expect(page).toHaveURL(/tab=team/)
    await expect(crewLevel.getByTestId("crews-level-team")).toHaveAttribute("aria-pressed", "true")
    await crumbs(page).last().click()
    await expect(page).not.toHaveURL(/tab=/)

    // An agent of the crew: one more level, ‹ <crew>.
    const agentRow = crewLevel.locator("[role=button][aria-label]").last()
    const agentName = (await agentRow.getAttribute("aria-label"))!
    await agentRow.click()
    await expect(page).toHaveURL(/agent=/)
    const agentLevel = panel(page).locator("[data-crews-level=agent]")
    await expect(agentLevel.getByRole("heading", { name: agentName })).toBeVisible()
    await expect(crumbs(page)).toHaveText([crewName, agentName])
    await expect.poll(() => seenH1(page)).toBe(0)
    await shot(page, "cr-04-agent-level")

    // Files from the agent level opens the agent's Files section with the chat panel's explorer.
    await agentLevel.getByTestId("crews-level-files").click()
    await expect(page).toHaveURL(/tab=files/)
    await expect(page.getByTestId("crew-files-audience-home")).toBeVisible({ timeout: 15_000 })
    await shot(page, "cr-05-agent-files")

    // The crew crumb is a link to the crew; ‹ goes up a level at a time.
    await crumbs(page).first().click()
    await expect(page).not.toHaveURL(/agent=/)
    await expect(crewLevel).toBeVisible()
    await agentRow.click()
    await agentLevel.getByRole("button", { name: `Back to ${crewName}` }).click()
    await expect(crewLevel).toBeVisible()
    await crewLevel.getByRole("button", { name: "Back to Crews" }).click()
    await expect(list(page)).toBeVisible()
    await expect(page).not.toHaveURL(/crew=/)

    // The Crews | Agents switch filters the list on the right.
    await panel(page).getByRole("radio", { name: "Agents" }).click()
    await expect(page).toHaveURL(/list=agents/)
    await expect(list(page)).toHaveAttribute("data-list", "agents")
    await expect(crumbs(page).last()).toHaveText("All agents")
    await shot(page, "cr-06-all-agents")
    await panel(page).getByRole("radio", { name: "Crews" }).click()

    // The area name in the top bar leads back to the first list.
    await page.locator("[data-crew-row]").first().click()
    await list(page).locator("[data-slot=quiet-row-detail]").getByRole("button", { name: /^Open / }).click()
    await expect(page).toHaveURL(/crew=/)
    await page.getByRole("link", { name: "Crews", exact: true }).first().click()
    await expect(list(page)).toBeVisible()

    expect(errors).toEqual([])
  })

  test("phone: the list, a row's detail, the crew page with its tabs", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/crews")
    await expect(list(page)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(page, "cr-20-phone-list")
    const firstRow = list(page).locator("[data-slot=quiet-row]").first()
    await firstRow.getByRole("button", { expanded: false }).click()
    await shot(page, "cr-21-phone-detail")
    await firstRow.locator("[data-slot=quiet-row-detail]").getByRole("button", { name: /^Open / }).click()
    await expect(page).toHaveURL(/crew=/)
    await expect(page.getByRole("tablist", { name: "Crew sections" })).toBeVisible()
    // A phone's top bar names only the area: the crew's name stays on the page.
    await expect.poll(() => seenH1(page)).toBe(1)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(page, "cr-22-phone-crew")
    expect(errors).toEqual([])
  })
})
