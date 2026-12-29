import AxeBuilder from "@axe-core/playwright"
import type { Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope, type FixtureScope } from "./fake-chat"

// Chat v5 right panel, tablet layout and accessibility basics (PRD P1–P5,
// P10, P11, ch. 8). Same footing as chat-v5.spec.ts: the fixture chat is
// answered in the browser (fake-chat.ts). The panel width preference is kept
// by a fake preference store here, for every test of this file and on the
// browser context (so a write flushed while the page closes is caught too):
// no width is ever stored on the server for the next spec to start from.

const thread = (page: Page) => page.getByTestId("v5-thread")
const replies = (page: Page, text: string) => thread(page).locator('[data-role="assistant"]').filter({ hasText: text })
const panel = (page: Page) => page.getByTestId("v5-right-panel")
const handle = (page: Page) => page.getByRole("separator", { name: "Resize side panel" })
const width = async (page: Page) => Number(await handle(page).getAttribute("aria-valuenow"))

/** The user preference API, for the panel keys only: PUT stores, GET returns the server's answer plus what was stored. */
async function fakePanelPreferences(page: Page): Promise<Record<string, unknown>> {
  const saved: Record<string, unknown> = {}
  await page.context().route("**/api/v1/me/preferences**", async route => {
    const request = route.request()
    const key = decodeURIComponent(new URL(request.url()).pathname.replace(/^\/api\/v1\/me\/preferences\/?/, ""))
    if (request.method() === "PUT" && key.startsWith("chat.v5.panel.")) {
      saved[key] = request.postDataJSON()
      return route.fulfill({ status: 200, json: { key, value: saved[key] } })
    }
    if (request.method() === "GET" && key === "") {
      const response = await route.fetch()
      const body = response.ok() ? await response.json().catch(() => ({})) : {}
      // The server's own panel keys are left out: each test starts from the default width.
      const server = Object.fromEntries(Object.entries(body && typeof body === "object" ? body : {}).filter(([k]) => !k.startsWith("chat.v5.panel.")))
      return route.fulfill({ status: 200, json: { ...server, ...saved } })
    }
    return route.fallback()
  })
  return saved
}

async function openChat(page: Page, chat: FakeChat, viewport = { width: 1440, height: 900 }): Promise<void> {
  await page.setViewportSize(viewport)
  await chat.install(page)
  await page.goto(chat.url)
  await expect(page.getByTestId("chat-v5-layout")).toBeVisible({ timeout: 20_000 })
  await expect(thread(page)).toBeVisible({ timeout: 20_000 })
}

/** Start from a closed panel, whatever this browser remembered. */
async function closedPanel(page: Page): Promise<void> {
  await expect(page.getByTestId("v5-rail")).toBeVisible({ timeout: 20_000 })
  if (await panel(page).isVisible()) {
    await panel(page).getByRole("button", { name: "Close side panel" }).click()
    // Closing hands the focus to the rail a frame later; a test that moved it before that would lose it.
    await expect(page.getByTestId("v5-rail").locator(":focus")).toHaveCount(1)
  }
  await expect(panel(page)).toBeHidden()
}

async function blurTextField(page: Page): Promise<void> {
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur())
}

let scope: FixtureScope
let saved: Record<string, unknown>

test.describe("Chat v5 browser contract · panel, tablet and accessibility", () => {
  test.beforeEach(async ({ page }) => {
    scope ??= await fixtureScope(page)
    saved = await fakePanelPreferences(page)
  })

  test("Alt+1 to Alt+4 open each tab with aria-current on its rail icon, Alt+0 toggles, a click on the active icon closes", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await closedPanel(page)
    await blurTextField(page)

    for (const [key, tab, title] of [["Alt+1", "artifacts", "Artifacts"], ["Alt+2", "work", "Work"], ["Alt+3", "memory", "Memory"], ["Alt+4", "files", "Files"]] as const) {
      await page.keyboard.press(key)
      await expect(panel(page)).toBeVisible()
      await expect(page.getByTestId(`v5-rail-${tab}`)).toHaveAttribute("aria-current", "page")
      await expect(page.getByTestId("v5-rail").locator("[aria-current=page]")).toHaveCount(1)
      // P3: the panel header names the open tab and has Close, no row of tabs.
      await expect(panel(page)).toHaveAttribute("aria-label", `${title} panel`)
      await expect(panel(page).locator("header").first().getByRole("tablist")).toHaveCount(0)
    }

    await page.keyboard.press("Alt+0")
    await expect(panel(page)).toBeHidden()
    // P1: the rail stays with the panel closed, and nothing is marked open.
    await expect(page.getByTestId("v5-rail")).toBeVisible()
    await expect(page.getByTestId("v5-rail").locator("[aria-current=page]")).toHaveCount(0)
    await page.keyboard.press("Alt+0")
    await expect(panel(page)).toBeVisible()

    // P2: a click on the active icon closes the panel.
    await page.getByTestId("v5-rail-files").click()
    await expect(panel(page)).toBeHidden()
  })

  test("the handle: a drag resizes, the width is kept after a reload, a double-click steps through presets, below 260 px closes", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await closedPanel(page)
    await page.getByTestId("v5-rail-work").click()
    await expect(panel(page)).toBeVisible()

    const before = await width(page)
    const box = (await handle(page).boundingBox())!
    const y = box.y + box.height / 2
    await page.mouse.move(box.x + box.width / 2, y)
    await page.mouse.down()
    // Towards the thread would hit the maximum on a 1440 row with the list open; narrower always has room (min 300).
    await page.mouse.move(box.x + box.width / 2 + 50, y, { steps: 4 })
    await page.mouse.move(box.x + box.width / 2 + 100, y, { steps: 4 })
    await page.mouse.up()
    await expect.poll(() => width(page)).toBeLessThan(before - 60)
    const dragged = await width(page)
    // P4: the width is the person's preference (chat.v5.panel.width.<user>), sent to the server.
    const storedWidth = () => Object.entries(saved).find(([k]) => k.startsWith("chat.v5.panel.width."))?.[1]
    await expect.poll(storedWidth).toBe(dragged)

    await page.reload()
    await expect(thread(page)).toBeVisible({ timeout: 20_000 })
    // At desktop width the panel opens on entry. Its active tab is restored
    // during hydration, so clicking Work here could toggle it closed.
    await expect(panel(page)).toHaveAttribute("data-layout", "desktop")
    await expect(panel(page)).toBeVisible()
    await expect(page.getByTestId("v5-rail-work")).toHaveAttribute("aria-current", "page")
    await expect.poll(() => width(page)).toBe(dragged)

    await handle(page).dblclick()
    await expect.poll(() => width(page)).not.toBe(dragged)

    // Dragged towards the right edge, past the closing width: the panel closes and the stored width stays.
    const stored = await width(page)
    const now = (await handle(page).boundingBox())!
    await page.mouse.move(now.x + now.width / 2, now.y + now.height / 2)
    await page.mouse.down()
    await page.mouse.move(now.x + stored - 100, now.y + now.height / 2, { steps: 6 })
    await page.mouse.up()
    await expect(panel(page)).toBeHidden()
    await page.getByTestId("v5-rail-work").click()
    await expect.poll(() => width(page)).toBe(stored)
  })

  test("tablet 820: entering a chat leaves the panel closed; it lies over the thread with a scrim; an outside click and Escape close it", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    // Desktop opens the panel by default. Wait for hydration so a click
    // cannot race the default open and toggle it closed.
    await openChat(page, chat)
    await expect(panel(page)).toHaveAttribute("data-layout", "desktop")
    await expect(panel(page)).toBeVisible()

    await page.setViewportSize({ width: 820, height: 1180 })
    await page.goto(chat.url)
    await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
    await expect(page.getByTestId("v5-rail")).toBeVisible()
    await expect(panel(page)).toBeHidden()
    await expect(page.getByTestId("v5-panel-scrim")).toHaveCount(0)

    await page.getByTestId("v5-rail-artifacts").click()
    await expect(panel(page)).toBeVisible()
    await expect(panel(page)).toHaveAttribute("data-layout", "tablet")
    // Over the thread, the panel takes the keyboard.
    await expect(panel(page).getByRole("button", { name: "Close side panel" })).toBeFocused()
    const scrim = page.getByTestId("v5-panel-scrim")
    await expect(scrim).toBeVisible()
    await scrim.click({ position: { x: 12, y: 200 } })
    await expect(panel(page)).toBeHidden()

    await page.getByTestId("v5-rail-memory").click()
    await expect(panel(page)).toBeVisible()
    await page.keyboard.press("Escape")
    await expect(panel(page)).toBeHidden()

    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
  })

  test("reduced motion: the working sails hold still and nothing in the chat loops; the run is announced once, politely", async ({ page }) => {
    await page.clock.install()
    await page.emulateMedia({ reducedMotion: "reduce" })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    const box = page.getByTestId("v5-composer").getByRole("textbox").first()
    await box.fill("Run the long task")
    await box.press("Enter")
    await expect.poll(() => chat.running).toBe(true)
    const announcer = page.getByTestId("v5-run-announcer")
    await expect(announcer).toHaveAttribute("aria-live", "polite")
    await expect(announcer).toHaveText(`${scope.agent.name} is working.`)

    const working = page.getByTestId("v5-working")
    await expect(working).toBeVisible()
    await page.clock.runFor(400)
    await expect(working.locator("g[data-sail][transform]")).toHaveCount(0)
    const looping = await page.evaluate(() => document.getAnimations().filter(animation => {
      const effect = animation.effect as KeyframeEffect | null
      const target = effect?.target as Element | null | undefined
      return animation.playState === "running" && effect?.getComputedTiming().iterations === Infinity && !!target?.closest("[data-testid=chat-v5-layout]")
    }).length)
    expect(looping).toBe(0)

    chat.streamText("Partly ")
    chat.streamText("done, ")
    await expect(announcer).toHaveText(`${scope.agent.name} is working.`)
    chat.finishRun("Partly done, now finished.")
    await expect(replies(page, "Partly done, now finished.")).toHaveCount(1, { timeout: 20_000 })
    await expect(announcer).toHaveText(`${scope.agent.name} finished the reply.`)
  })

  test("accessibility (axe, WCAG 2 A and AA) in dark mode: the thread with the side panel has no serious or critical violation", async ({ page }) => {
    await page.emulateMedia({ colorScheme: "dark" })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
    expect(await page.evaluate(() => document.documentElement.className)).toMatch(/dark/)
    if (!(await panel(page).isVisible())) await page.getByTestId("v5-rail-artifacts").click()
    await expect(panel(page)).toBeVisible()
    await page.evaluate(() => Promise.all(document.getAnimations().filter(a => a.effect?.getComputedTiming().iterations !== Infinity).map(a => a.finished.catch(() => undefined))))
    const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa"]).analyze()
    const serious = results.violations.filter(v => v.impact === "critical" || v.impact === "serious")
    expect(serious.map(v => `${v.id}: ${v.nodes.map(n => `${n.target.join(" ")} <${n.html.slice(0, 120)}>`).join(" | ")}`)).toEqual([])
  })

  test("keyboard: every control from the header to the rail is reachable with Tab and shows a focus ring", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
    await closedPanel(page)

    // Tab from the header's first control: the header, the thread's actions, the composer, then the rail.
    const required = ["v5-copy-link", "More", "v5-rail-artifacts", "v5-rail-work", "v5-rail-memory", "v5-rail-files"]
    await page.getByTestId("v5-header-agent").focus()
    const reached = new Map<string, boolean>()
    for (let i = 0; i < 80 && !reached.has("v5-rail-files"); i++) {
      await page.keyboard.press("Tab")
      const focused = await page.evaluate(() => {
        const el = document.activeElement as HTMLElement | null
        if (!el || el === document.body) return null
        const style = getComputedStyle(el)
        const ring = (style.outlineStyle !== "none" && parseFloat(style.outlineWidth) > 0) || style.boxShadow !== "none"
        return { id: el.dataset.testid ?? el.getAttribute("aria-label") ?? el.tagName, ring }
      })
      if (focused) reached.set(focused.id, focused.ring)
    }
    for (const id of required) {
      expect(reached.has(id), `${id} is reachable with Tab`).toBe(true)
      expect(reached.get(id), `${id} shows a focus ring`).toBe(true)
    }
  })
})
