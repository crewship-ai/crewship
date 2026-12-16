import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Skills on a real server with real data (no
// fixtures): /skills opens its first list (the Library, no home page), the
// library is quiet rows whose detail opens under the row with Open and Give
// to agents, the open skill is a panel level ("‹ <list>", its sections, the
// list's other skills), every crumb is a working link and no page repeats the
// path as a visible heading. Nothing is changed on the server: Give to agents
// is opened and closed again.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4-skills.spec.ts --project=chromium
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
const rows = (page: Page) => page.locator("[data-slot=skills-library] [data-slot=quiet-row]")
/** Headings a person sees in the content (an sr-only one is 1 px wide). */
const seenH1 = (page: Page) =>
  page.evaluate(() => Array.from(document.querySelectorAll("main h1")).filter((h) => h.getBoundingClientRect().width > 2).length)

test.describe("Harbor 4 Skills", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("Library → detail under the row → skill level → sections and siblings → back by the crumbs and ‹", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/skills")

    // The first list, no home page (rule 7); the path says the view; no h1 repeats it.
    await expect(rows(page).first()).toBeVisible()
    await expect(crumbs(page).last()).toHaveText("Library")
    await expect.poll(() => seenH1(page)).toBe(0)
    await expect(page.locator("[data-slot=skills-table]")).toHaveCount(0)
    await expect(panel(page).locator("[data-skills-level=root]")).toBeVisible()
    await shot(page, "sk-01-library")

    // A row opens its detail under it, one at a time, with the main actions.
    const first = rows(page).first()
    await first.getByRole("button", { expanded: false }).click()
    const detail = first.locator("[data-slot=quiet-row-detail]")
    await expect(detail).toBeVisible()
    await expect(page.locator("[data-slot=quiet-row-detail]")).toHaveCount(1)
    const name = (await detail.getAttribute("aria-label"))!
    expect(name).toBeTruthy()
    await shot(page, "sk-02-detail-under-row")

    // Give to agents opens the picker straight from the row; closing it changes nothing.
    const give = detail.getByRole("button", { name: "Give to agents" })
    if (await give.count()) {
      await give.click()
      await expect(page.getByRole("dialog")).toBeVisible()
      await shot(page, "sk-03-give-from-row")
      await page.keyboard.press("Escape")
      await expect(page.getByRole("dialog")).toHaveCount(0)
    }

    // Open: the skill is a panel level (‹ Library + its name), the path ends with it.
    await detail.getByRole("button", { name: "Open", exact: true }).click()
    await expect(page).toHaveURL(/skill=/)
    const level = panel(page).locator("[data-skills-level=skill]")
    await expect(level.getByRole("heading", { name })).toBeVisible()
    await expect(level.getByRole("button", { name: "Back to Library" })).toBeVisible()
    await expect(crumbs(page).last()).toHaveText(name)
    await expect(crumbs(page).nth(-2)).toHaveText("Library")
    await expect.poll(() => seenH1(page)).toBe(0)
    await expect(page.getByRole("tablist", { name: "Skill sections" })).toBeHidden()
    await shot(page, "sk-04-skill-level")

    // A section from the panel level.
    await level.getByTestId("skills-level-md").click()
    await expect(page).toHaveURL(/tab=md/)
    await shot(page, "sk-05-skill-md")

    // Another skill of the same list is one click away.
    const siblings = level.getByRole("navigation", { name: "Skills in Library" })
    const other = siblings.locator("[role=button]:not([aria-current=page])").first()
    if (await siblings.count() && await other.count()) {
      const otherName = (await other.innerText()).trim()
      await other.click()
      await expect(crumbs(page).last()).toHaveText(otherName)
      await expect(level.getByRole("heading", { name: otherName })).toBeVisible()
    }

    // The list crumb closes the skill and goes back to the list.
    await crumbs(page).filter({ hasText: /^Library$/ }).click()
    await expect(page).not.toHaveURL(/skill=/)
    await expect(panel(page).locator("[data-skills-level=root]")).toBeVisible()
    await expect(crumbs(page).last()).toHaveText("Library")

    // Another view: the path follows it; ‹ on a skill goes back to that view.
    await panel(page).getByTestId("skills-view-used").click()
    await expect(crumbs(page).last()).toHaveText("On agents")
    if (await rows(page).count()) {
      const r = rows(page).first()
      await r.getByRole("button", { expanded: false }).click()
      await r.locator("[data-slot=quiet-row-detail]").getByRole("button", { name: "Open", exact: true }).click()
      await panel(page).getByRole("button", { name: "Back to On agents" }).click()
      await expect(page).not.toHaveURL(/skill=/)
      await expect(crumbs(page).last()).toHaveText("On agents")
    }
    await shot(page, "sk-06-on-agents")

    expect(errors, errors.join("\n")).toEqual([])
  })

  test("phone: quiet rows, detail under the row, the skill page keeps its name and sections", async ({ page }) => {
    const errors = watchErrors(page)
    await page.setViewportSize({ width: 390, height: 844 })
    await seed(page)
    await page.goto("/skills")
    await expect(rows(page).first()).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(page, "sk-20-phone-library")

    const first = rows(page).first()
    await first.getByRole("button", { expanded: false }).click()
    const detail = first.locator("[data-slot=quiet-row-detail]")
    await expect(detail).toBeVisible()
    const name = (await detail.getAttribute("aria-label"))!
    await shot(page, "sk-21-phone-detail")
    await detail.getByRole("button", { name: "Open", exact: true }).click()
    await expect(page.getByRole("heading", { level: 1, name })).toBeVisible()
    await expect(page.getByRole("tablist", { name: "Skill sections" })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await shot(page, "sk-22-phone-skill")

    expect(errors, errors.join("\n")).toEqual([])
  })
})
