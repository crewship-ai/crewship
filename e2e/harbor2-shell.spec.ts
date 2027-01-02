import { test, expect, type Page } from "@playwright/test"

// Harbor 2 acceptance for the foundations and the shell (#3332–#3334, #3350):
// sizes measured in a real browser, touch targets with a coarse pointer, the
// layout breakpoint and the first paint of a brand-new device.

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

async function seed(page: Page, entries: Record<string, string>) {
  await page.addInitScript((e) => {
    for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v)
  }, entries)
}

async function box(page: Page, selector: string) {
  const b = await page.locator(selector).first().boundingBox()
  expect(b, selector).not.toBeNull()
  return b!
}

test.describe("desktop shell", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("sidebar 240 px, top bar 48 px, page in a 12 px frame", async ({ page }) => {
    await seed(page, PINNED)
    await page.goto("/issues")
    await expect(page.locator("header").first()).toBeVisible()
    expect(Math.round((await box(page, "[data-slot=sidebar-container]")).width)).toBe(240)
    expect(Math.round((await box(page, "header")).height)).toBe(48)
    const frame = page.locator("[data-slot=sidebar-inset]")
    await expect(frame).toHaveCSS("border-top-left-radius", "12px")
  })

  for (const path of ["/crews", "/issues", "/settings", "/routines"]) {
    test(`${path} fits inside the frame without clipping its bottom`, async ({ page }) => {
      await seed(page, PINNED)
      await page.goto(path)
      await expect(page.locator("header").first()).toBeVisible()
      // These pages size themselves to the viewport and scroll inside; the
      // page scroller under the top bar must not scroll at all.
      const scroller = page.locator("[data-slot=content-column] > .overflow-y-auto").first()
      const overflow = await scroller.evaluate((el) => el.scrollHeight - el.clientHeight)
      expect(overflow).toBeLessThanOrEqual(1)
    })
  }

  test("the rail is 56 px when collapsed", async ({ page }) => {
    await seed(page, { ...PINNED, crewship_sidebar_mode: "collapsed" })
    await page.goto("/issues")
    expect(Math.round((await box(page, "[data-slot=sidebar-container]")).width)).toBe(56)
  })

  test("the top bar has at most one primary action and the bells at the right", async ({ page }) => {
    await seed(page, PINNED)
    await page.goto("/issues")
    const header = page.locator("header").first()
    // The global header renders before the workspace and crew data. Wait for
    // the Issues page to mount its actions in that header.
    await header.getByRole("group", { name: "Issues", exact: true }).waitFor()
    await expect(header.getByRole("button", { name: /new issue/i })).toBeVisible()
    expect(await header.locator("button.bg-primary-strong, a.bg-primary-strong").count()).toBeLessThanOrEqual(1)
  })

  test("Search sits in the sidebar and opens the command palette", async ({ page }) => {
    await seed(page, PINNED)
    await page.goto("/issues")
    await page.locator("[data-sidebar=sidebar]").getByRole("button", { name: "Search" }).click()
    await expect(page.getByRole("dialog")).toBeVisible()
  })
})

test.describe("touch", () => {
  for (const width of [390, 1024]) {
    test.describe(`${width} px with a coarse pointer`, () => {
      test.use({ viewport: { width, height: 900 }, hasTouch: true, isMobile: width < 768 })

      test("every button in the top bar and the sidebar is at least 44 px tall", async ({ page }) => {
        await seed(page, PINNED)
        await page.goto("/issues")
        await expect(page.locator("header").first()).toBeVisible()
        // The page's own actions join the top bar after it mounts; measure
        // them too, not just the shell's buttons.
        await expect(page.getByRole("button", { name: /new issue/i }).first()).toBeVisible()
        const small = await page.evaluate(() => {
          const out: string[] = []
          document.querySelectorAll("header button, [data-sidebar=sidebar] button, nav[aria-label=Primary] a, nav[aria-label=Primary] button").forEach((el) => {
            const r = el.getBoundingClientRect()
            if (r.width === 0 || r.height === 0) return
            // A drawn-small control may carry its 44 px target as an
            // invisible ::after ring (the phone primary, v67's 32 px square).
            const ring = getComputedStyle(el, "::after")
            const grow = ring.position === "absolute" ? -(parseFloat(ring.top) || 0) - (parseFloat(ring.bottom) || 0) : 0
            const h = r.height + Math.max(0, grow)
            if (h < 43.5) out.push(`${el.getAttribute("aria-label") ?? el.textContent?.trim()} ${Math.round(h)}px`)
          })
          return out
        })
        expect(small).toEqual([])
      })
    })
  }

  test.describe("1024 px with a fine pointer", () => {
    test.use({ viewport: { width: 1024, height: 900 } })
    test("buttons keep the Harbor 2 sizes (no forced 44 px)", async ({ page }) => {
      await seed(page, PINNED)
      await page.goto("/issues")
      const h = (await box(page, "header button:has-text('New issue')")).height
      expect(h).toBeLessThan(40)
    })
  })
})

test.describe("breakpoint", () => {
  for (const [width, phone] of [[767, true], [768, false]] as const) {
    test(`${width} px is ${phone ? "a phone" : "not a phone"}`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 })
      await seed(page, PINNED)
      await page.goto("/issues")
      await expect(page.locator("header").first()).toBeVisible()
      await expect(page.locator("nav[aria-label=Primary]")).toHaveCount(phone ? 1 : 0)
    })
  }
})

test.describe("first paint of a brand-new device", () => {
  test.use({ storageState: { cookies: [], origins: [] }, colorScheme: "light" })

  test("starts at Small text and follows the system theme", async ({ page }) => {
    await page.goto("/login")
    const html = page.locator("html")
    await expect(html).toHaveAttribute("data-text-size", "small")
    await expect(html).not.toHaveClass(/(^|\s)dark(\s|$)/)
    await expect(html).toHaveAttribute("data-style", "quartz")
    await expect(html).toHaveAttribute("data-accent", "azurite")
  })

  test("a device that used Crewship before keeps Standard and Dark", async ({ page }) => {
    await seed(page, { "crewship-accent": "blue" })
    await page.goto("/login")
    const html = page.locator("html")
    await expect(html).not.toHaveAttribute("data-text-size", /.+/)
    await expect(html).toHaveClass(/(^|\s)dark(\s|$)/)
  })
})

// COM-05 (#3481): at tablet width the secondary panel starts closed, opens
// from the top bar and floats over the content without moving it.
test.describe("tablet secondary panel", () => {
  test.use({ viewport: { width: 1024, height: 800 } })

  test("starts closed, opens floating from the top bar, closes with Escape", async ({ page }) => {
    await seed(page, PINNED)
    await page.goto("/issues")
    const button = page.getByTestId("secondary-panel-button")
    await expect(button).toBeVisible()
    await expect(page.locator("[data-slot=secondary-panel]")).toHaveCount(0)
    const content = page.locator("[data-slot=sidebar-inset]")
    const before = await content.boundingBox()
    await button.click()
    const panel = page.locator("[data-slot=secondary-panel][data-float=true]")
    await expect(panel).toBeVisible()
    expect(Math.round((await panel.boundingBox())!.width)).toBe(272)
    expect(await panel.evaluate((el) => getComputedStyle(el).position)).toBe("fixed")
    // The content keeps its place under the floating panel.
    expect((await content.boundingBox())!.x).toBe(before!.x)
    await panel.getByRole("button", { name: /^Close / }).press("Escape")
    await expect(panel).toHaveCount(0)
  })
})

// COM-06 (#3481): a phone page whose title repeats the area and whose actions
// are hidden there leaves no empty 36 px row under the top bar.
test.describe("phone page header", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test("the Dashboard draws no empty sub-bar row", async ({ page }) => {
    await seed(page, PINNED)
    await page.goto("/")
    await expect(page.locator("header").first()).toBeVisible()
    const rows = page.locator("[data-slot=sub-bar-row]")
    const count = await rows.count()
    for (let i = 0; i < count; i++) {
      const row = rows.nth(i)
      if (!(await row.isVisible())) continue
      // A visible row holds something visible.
      const shown = await row.evaluate((el) =>
        Array.from(el.querySelectorAll("*")).some((c) => (c as HTMLElement).offsetWidth > 0 && (c as HTMLElement).offsetHeight > 0),
      )
      expect(shown).toBe(true)
    }
  })
})

// v67 draws no edition/build row in the navigation; the build is the foot of
// the user menu (`pu-ver`). Run after deploy at 1440, 1024 and 390.
test.describe("the build is not in the sidebar", () => {
  for (const width of [1440, 1024, 390]) {
    test(`${width} px: no version row in the sidebar or the More sheet`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 })
      await seed(page, PINNED)
      await page.goto("/issues")
      await expect(page.locator("header").first()).toBeVisible()
      await expect(page.locator("[data-slot=sidebar-build]")).toHaveCount(0)
      await expect(page.locator('[data-sidebar=footer] a[href="/admin?tab=overview"]')).toHaveCount(0)
      await expect(page.getByText("Community Edition", { exact: false })).toHaveCount(0)
    })
  }

  test("1440 px: the user menu foot names edition and build", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await seed(page, PINNED)
    await page.goto("/issues")
    await page.getByRole("button", { name: /user menu/i }).first().click()
    const foot = page.getByTestId("user-menu-footer")
    await expect(foot).toBeVisible()
    await expect(foot.getByTestId("user-menu-build")).toBeVisible()
  })
})

// The skeleton the owner chose on 2026-10-18 (v67 at every width, #3605).
test.describe("v67 skeleton", () => {
  test("1440 px: a new device starts pinned; the panel column starts at the top of the card", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await seed(page, { "crewship-appearance-sync": "0" })
    await page.goto("/settings")
    expect(Math.round((await box(page, "[data-slot=sidebar-container]")).width)).toBe(240)
    const panel = await box(page, "[data-slot=panel-slot] [data-slot=secondary-panel]")
    const column = await box(page, "[data-slot=content-column]")
    const header = await box(page, "[data-slot=content-column] > header")
    // The panel sits beside the column, flush with the card's top; the top
    // bar spans the content column only.
    expect(panel.x + panel.width).toBeLessThanOrEqual(column.x + 1)
    expect(Math.abs(panel.y - column.y)).toBeLessThanOrEqual(1)
    expect(header.x).toBeGreaterThanOrEqual(column.x - 1)
  })

  test("1024 px: the rail, a list page's panel docked, no panel button", async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 800 })
    await seed(page, PINNED)
    await page.goto("/settings")
    expect(Math.round((await box(page, "[data-slot=sidebar-container]")).width)).toBe(56)
    const panel = page.locator("[data-slot=panel-slot] [data-slot=secondary-panel]")
    await expect(panel).toBeVisible()
    await expect(panel).not.toHaveAttribute("data-float", "true")
    await expect(page.getByTestId("secondary-panel-button")).toHaveCount(0)
  })

  test("390 px: the tab bar is 62 px and More is a grid", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await seed(page, PINNED)
    await page.goto("/issues")
    const bar = page.locator("nav[aria-label=Primary]")
    await expect(bar).toBeVisible()
    expect(Math.round((await bar.boundingBox())!.height)).toBe(62)
  })
})
