import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Inbox and Chat on a real server with real data
// (no fixtures): the panel is a stack of levels with "‹ Parent" in one
// header, the top bar's path is made of working links, and the sidebar opens
// a section's first list. Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/inbox-chat.spec.ts --project=chromium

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
const levelTitle = (page: Page) => panel(page).locator("[data-slot=panel-level] h2")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")

test.describe("Harbor 4 Inbox", () => {
  test("the sidebar opens a list level; ‹ Inbox goes to the places; crumbs lead back", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/dashboard")
    await page.getByRole("link", { name: /^Inbox/ }).first().click()
    await expect(page).toHaveURL(/\/inbox/)

    // A list level: "‹ Inbox" and the place's name in one header.
    const back = panel(page).getByRole("button", { name: "Back to Inbox" })
    await expect(back).toBeVisible()
    const place = (await levelTitle(page).textContent())?.trim() ?? ""
    expect(["To handle", "Updates", "History"]).toContain(place)
    await expect(crumbs(page).last()).toHaveText(place)
    // The area crumb is a link to the first list.
    await expect(page.locator("[data-slot=area-crumb-link]")).toHaveAttribute("href", "/inbox")
    // No Overview any more, and nothing opens by itself.
    await expect(panel(page).getByRole("button", { name: "Overview" })).toHaveCount(0)
    await expect(page.getByTestId("inbox-nothing-open")).toBeVisible()

    // Up to the root: the three places as quiet rows, nothing selected.
    await back.click()
    await expect(page).toHaveURL(/view=root/)
    await expect(levelTitle(page)).toHaveText("Inbox")
    const places = panel(page).getByRole("tablist", { name: "Inbox spaces" }).getByRole("tab")
    await expect(places).toHaveCount(3)
    for (const tab of await places.all()) await expect(tab).toHaveAttribute("aria-selected", "false")
    await expect(crumbs(page)).toHaveCount(0)

    // Into Updates and, when it has a row, open it: Inbox › Updates › kind.
    await panel(page).getByRole("tab", { name: /Updates/ }).click()
    await expect(levelTitle(page)).toHaveText("Updates")
    const rows = panel(page).getByTestId("inbox-row")
    if (await rows.count()) {
      await rows.first().click()
      await expect(page).toHaveURL(/item=/)
      await expect(crumbs(page)).toHaveCount(2)
      await expect(crumbs(page).first()).toHaveText("Updates")
      // The place's crumb closes the item and keeps the list.
      await crumbs(page).first().click()
      await expect(page).not.toHaveURL(/item=/)
      await expect(page.getByTestId("inbox-nothing-open")).toBeVisible()
    }
    expect(errors).toEqual([])
  })

  test("panel and area icons are neutral, not coloured tiles", async ({ page }) => {
    await seed(page)
    await page.goto("/inbox?view=root")
    await expect(levelTitle(page)).toHaveText("Inbox")
    const tile = page.locator(".area-tile").first()
    const [color, text] = await tile.evaluate((el) => {
      const probe = document.createElement("span")
      probe.className = "text-muted-foreground"
      document.body.appendChild(probe)
      const muted = getComputedStyle(probe).color
      probe.remove()
      return [getComputedStyle(el).color, muted]
    })
    expect(color).toBe(text)
  })
})

test.describe("Harbor 4 Chat", () => {
  test("Chat › Agents › agent: the panel levels and the path follow each other", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/dashboard")
    await page.getByRole("link", { name: /^Chat/ }).first().click()
    await expect(page).toHaveURL(/\/chat/)
    // Let the roster and the last chat settle: the list remounts once the
    // workspace and the person are known.
    await page.waitForLoadState("networkidle")

    // The sidebar opens a place's list (rule 7), never a home page.
    const up = panel(page).getByRole("button", { name: /^Back to (Chat|Agents)$/ })
    await expect(up).toBeVisible()
    await expect(page.locator("[data-slot=area-crumb-link]")).toHaveAttribute("href", "/chat")
    if (await panel(page).getByRole("button", { name: "Back to Agents" }).count()) {
      await panel(page).getByRole("button", { name: "Back to Agents" }).click()
    }
    await panel(page).getByRole("button", { name: "Back to Chat" }).click()

    // Root: Channels, People and Agents as quiet rows.
    await expect(levelTitle(page)).toHaveText("Chat")
    const places = panel(page).getByRole("tablist", { name: "Chat spaces" }).getByRole("tab")
    await expect(places).toHaveCount(3)

    // Agents level, then one agent: "‹ Agents" with its name in one header.
    await panel(page).getByRole("tab", { name: /Agents/ }).click()
    await expect(levelTitle(page)).toHaveText("Agents")
    const firstAgent = panel(page).locator("[data-agent-row]").first()
    test.skip(!(await firstAgent.count()), "no agents on this server")
    await firstAgent.click()
    const agentName = (await levelTitle(page).textContent())?.trim() ?? ""
    expect(agentName).not.toBe("Agents")
    await expect(panel(page).getByRole("button", { name: "Back to Agents" })).toBeVisible()
    await expect(panel(page).getByRole("heading", { level: 2 })).toHaveCount(1)

    // The path names Agents and the agent unless another chat is open on the
    // right; its Agents crumb always leads back to the Agents level.
    const agentsCrumb = crumbs(page).filter({ hasText: /^Agents$/ })
    if (await agentsCrumb.count()) {
      await agentsCrumb.first().click()
      await expect(levelTitle(page)).toHaveText("Agents")
    }
    expect(errors).toEqual([])
  })

  test("Esc goes up one level from a place's list", async ({ page }) => {
    await seed(page)
    await page.goto("/chat")
    const list = page.getByRole("navigation", { name: "Conversations" })
    await expect(list).toBeVisible()
    await page.waitForLoadState("networkidle")
    if (await panel(page).getByRole("button", { name: "Back to Agents" }).count()) {
      await panel(page).getByRole("button", { name: "Back to Agents" }).click()
    }
    await expect(panel(page).getByRole("button", { name: "Back to Chat" })).toBeVisible()
    await panel(page).getByRole("button", { name: "Back to Chat" }).focus()
    await page.keyboard.press("Escape")
    await expect(levelTitle(page)).toHaveText("Chat")
  })
})
