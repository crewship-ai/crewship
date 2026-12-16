import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for the shell on a real server with real data: the
// main sidebar walks every section to its first list (rule 7: no home page),
// the area crumb in the top bar names it and leads back there, the sidebar
// marks it, no visible h1 repeats it; the Inbox badge is one number in the
// sidebar, the top-bar bell, the phone tab and the More sheet; the Dashboard
// says each fact once, its tiles are neutral and every link leads into the
// right section level. The phone walks the tab bar and the More sheet. Nothing
// is changed on the server.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/shell.spec.ts --project=chromium
// E2E_SHOTS=<dir> also saves screenshots of each step there.

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

/** The sidebar's sections, in order, with the address each opens. */
const SECTIONS: { title: string; href: string }[] = [
  { title: "Dashboard", href: "/" },
  { title: "Inbox", href: "/inbox" },
  { title: "Chat", href: "/chat" },
  { title: "Activity", href: "/activity" },
  { title: "Issues", href: "/issues" },
  { title: "Routines", href: "/routines" },
  { title: "Artifacts", href: "/artifacts" },
  { title: "Calendar", href: "/calendar" },
  { title: "Crews", href: "/crews" },
  { title: "Skills", href: "/skills" },
  { title: "Vault", href: "/credentials" },
  { title: "Integrations", href: "/integrations" },
  { title: "Settings", href: "/settings" },
]

async function seed(page: Page, mode = "pinned") {
  await page.addInitScript((e) => {
    for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v)
  }, { ...PINNED, crewship_sidebar_mode: mode })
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

const sidebar = (page: Page) => page.locator("[data-slot=sidebar-inner]")
const navLink = (page: Page, title: string) =>
  sidebar(page).getByRole("link", { name: new RegExp(`^${title}(,|$)`) })
const areaCrumb = (page: Page) => page.locator("[data-slot=area-crumb-link]")
/** Visible h1 texts in the content (an sr-only one is 1 px wide). */
const seenH1 = (page: Page) =>
  page.evaluate(() => Array.from(document.querySelectorAll("main h1")).filter((h) => h.getBoundingClientRect().width > 2).map((h) => h.textContent?.trim() ?? ""))
const inSection = (page: Page, href: string) => {
  const path = new URL(page.url()).pathname
  return href === "/" ? path === "/" : path === href || path.startsWith(`${href}/`)
}

test.describe("Harbor 4 shell", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("the sidebar opens every section's first list; the area crumb leads back; one Inbox number", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/")
    await expect(page.getByTestId("dashboard-greeting")).toBeVisible()

    // Order and groups: the places you start from, then Work, then Build; Settings at the foot.
    const titles = await sidebar(page).locator("a").evaluateAll((as) =>
      as.map((a) => (a.querySelector(".rail-label")?.textContent ?? "").trim()).filter(Boolean))
    expect(titles.filter((t) => SECTIONS.some((s) => s.title === t))).toEqual(SECTIONS.map((s) => s.title))
    await expect(sidebar(page).locator("[aria-label=Work]")).toHaveCount(1)
    await expect(sidebar(page).locator("[aria-label=Build]")).toHaveCount(1)
    // Neutral icons: no concept tint on any sidebar tile.
    expect(await sidebar(page).locator("[data-slot=concept-tile]:not([data-neutral])").count()).toBe(0)

    // One Inbox number: the sidebar row says what the bell says.
    await expect.poll(async () => {
      const side = await navLink(page, "Inbox").locator("[data-slot=rail-count]").textContent({ timeout: 1_000 }).catch(() => null)
      const bell = await page.getByTestId("bell-badge").textContent({ timeout: 1_000 }).catch(() => null)
      return (side ?? "0") === (bell ?? "0")
    }, { timeout: 15_000 }).toBe(true)
    await shot(page, "sh-01-dashboard-sidebar")

    for (const { title, href } of SECTIONS) {
      // Start each walk somewhere else, so the click is a real move.
      await navLink(page, title).click()
      await expect.poll(() => inSection(page, href), { message: `${title} opens ${href}` }).toBe(true)
      await expect(navLink(page, title)).toHaveAttribute("data-active", "true")
      // The area crumb names the section and points at its first list.
      await expect(areaCrumb(page)).toHaveText(title)
      await expect(areaCrumb(page)).toHaveAttribute("href", href)
      // No visible heading repeats the area (rule 1); the Dashboard's greeting is not a crumb.
      expect((await seenH1(page)).filter((h) => h === title), `${title} repeats its crumb as h1`).toEqual([])
      await shot(page, `sh-10-${title.toLowerCase()}`)

      // The path leads back: the area crumb returns to the first list.
      await areaCrumb(page).click()
      await expect.poll(() => inSection(page, href)).toBe(true)
      await expect(navLink(page, title)).toHaveAttribute("data-active", "true")
    }

    expect(errors, errors.join("\n")).toEqual([])
  })

  test("the Dashboard says each fact once and every link leads into its section's level", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/")
    const greeting = page.getByTestId("dashboard-greeting")
    await expect(greeting).toBeVisible()

    // Under the greeting only the date: the counts are the tiles, Running now and Up next.
    const meta = (await greeting.evaluate((h) => h.nextElementSibling?.textContent ?? "")).trim()
    expect(meta).not.toMatch(/need|running|next routine/i)
    // Issues for review are not repeated as an attention tile.
    await expect(page.locator("[data-slot=attention-tile]").filter({ hasText: /for review/i })).toHaveCount(0)
    // Neutral tiles in the cards (colour only on state, counts and avatars).
    await expect(page.locator("[data-slot=dash-card]").first()).toBeVisible()
    expect(await page.locator("main [data-slot=concept-tile]:not([data-neutral])").count()).toBe(0)
    await shot(page, "sh-20-dashboard")

    // Each attention tile leads into a section level (a filtered list), never a home page.
    const LEVELS = [/^\/inbox\?attention=/, /^\/credentials\?view=expiring$/, /^\/crews\?status=needs$/, /^\/settings/]
    for (const href of await page.locator("[data-slot=attention-tile]").evaluateAll((as) => as.map((a) => a.getAttribute("href") ?? ""))) {
      expect(LEVELS.some((re) => re.test(href)), `attention tile → ${href}`).toBe(true)
    }

    // Each card's link opens that section and the sidebar marks it.
    const CARD_LINKS: [string, string, string][] = [
      ["All issues", "/issues", "Issues"],
      ["Calendar", "/calendar", "Calendar"],
      ["Crews", "/crews", "Crews"],
      ["Report", "/activity", "Activity"],
      ["All artifacts", "/artifacts", "Artifacts"],
    ]
    for (const [label, href, title] of CARD_LINKS) {
      const link = page.locator("[data-slot=dash-card] header").getByRole("link", { name: label, exact: true })
      if (!(await link.count())) continue
      await link.first().click()
      await expect.poll(() => inSection(page, href), { message: `${label} → ${href}` }).toBe(true)
      await expect(navLink(page, title)).toHaveAttribute("data-active", "true")
      await navLink(page, "Dashboard").click()
      await expect(greeting).toBeVisible()
    }

    // A row in a card opens its own page in the section (first row of any card list).
    const row = page.locator("[data-slot=dash-card] [data-slot=dash-line] a").first()
    if (await row.count()) {
      const href = (await row.getAttribute("href"))!
      await row.click()
      await expect.poll(() => new URL(page.url()).pathname).toBe(new URL(href, page.url()).pathname)
      await shot(page, "sh-21-dashboard-row-target")
    }

    expect(errors, errors.join("\n")).toEqual([])
  })

  test("collapsed: the rail keeps every section and the Inbox number on its icon", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page, "collapsed")
    await page.goto("/")
    await expect(page.getByTestId("dashboard-greeting")).toBeVisible()
    for (const { title } of SECTIONS) await expect(navLink(page, title)).toHaveCount(1)
    const badge = await navLink(page, "Inbox").locator("[data-slot=rail-badge]").textContent({ timeout: 1_000 }).catch(() => null)
    const bell = await page.getByTestId("bell-badge").textContent({ timeout: 1_000 }).catch(() => null)
    expect(badge ?? "0").toBe(bell ?? "0")
    await navLink(page, "Issues").click()
    await expect.poll(() => inSection(page, "/issues")).toBe(true)
    await shot(page, "sh-30-collapsed")
    expect(errors, errors.join("\n")).toEqual([])
  })
})

test.describe("Harbor 4 shell on a phone", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test("the tab bar and the More sheet open every section's first list", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/")
    const tabs = page.locator("[data-slot=mobile-tab-bar]")
    await expect(tabs).toBeVisible()
    await expect(tabs.getByRole("link")).toHaveText([/Home/, /Inbox/, /Chat/, /Issues/])
    await shot(page, "sh-40-phone-dashboard")

    for (const [label, href] of [["Inbox", "/inbox"], ["Chat", "/chat"], ["Issues", "/issues"], ["Home", "/"]] as const) {
      await tabs.getByRole("link", { name: new RegExp(`^${label}`) }).click()
      await expect.poll(() => inSection(page, href), { message: `tab ${label} → ${href}` }).toBe(true)
      await expect(tabs.getByRole("link", { name: new RegExp(`^${label}`) })).toHaveAttribute("aria-current", "page")
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    }

    // More: every destination, neutral tiles, the Inbox count agrees with the tab's dot.
    await tabs.getByRole("button", { name: "More" }).click()
    const grid = page.getByRole("list", { name: "Navigation" })
    await expect(grid).toBeVisible()
    expect(await grid.locator("[data-slot=concept-tile]:not([data-neutral])").count()).toBe(0)
    const moreCount = await grid.locator(".more-count").textContent({ timeout: 1_000 }).catch(() => null)
    await expect(tabs.locator("[data-slot=tab-inbox-dot]")).toHaveCount(moreCount ? 1 : 0)
    // The sheet slides up; let it land before the picture.
    await grid.evaluate((el) => Promise.all(el.closest("[role=dialog]")?.getAnimations({ subtree: true }).map((a) => a.finished) ?? []))
    await shot(page, "sh-41-phone-more")
    await page.keyboard.press("Escape")

    for (const { title, href } of SECTIONS.filter((s) => s.href !== "/")) {
      await tabs.getByRole("button", { name: "More" }).click()
      await page.getByRole("list", { name: "Navigation" }).getByRole("link", { name: new RegExp(`^${title}`) }).click()
      await expect.poll(() => inSection(page, href), { message: `More › ${title} → ${href}` }).toBe(true)
      await expect(page.getByRole("list", { name: "Navigation" })).toHaveCount(0)
      expect(await page.evaluate(() => document.documentElement.scrollWidth), `${title} scrolls sideways`).toBeLessThanOrEqual(390)
    }
    await shot(page, "sh-42-phone-last")
    expect(errors, errors.join("\n")).toEqual([])
  })
})
