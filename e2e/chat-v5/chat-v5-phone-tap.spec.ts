import type { Locator, Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope } from "./fake-chat"

// On a phone the tab bar steps aside while a field has focus. A tap on Send or
// Save takes that focus; the bar used to come back before the click landed, the
// page moved up by its height and the first tap hit something else.

test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

const typing = (page: Page) => page.evaluate(() => document.documentElement.dataset.typing !== undefined)
const tabBar = (page: Page) => page.locator('[data-slot="mobile-tab-bar"]')

async function openChat(page: Page): Promise<{ box: Locator; send: Locator }> {
  const chat = new FakeChat(await fixtureScope(page))
  await chat.install(page)
  await page.goto(chat.url)
  const composer = page.getByTestId("v5-composer")
  const box = composer.getByRole("textbox").first()
  await expect(box).toBeVisible({ timeout: 20_000 })
  return { box, send: composer.getByRole("button", { name: "Submit", exact: true }) }
}

async function type(page: Page, box: Locator, text: string): Promise<void> {
  await box.tap()
  await page.keyboard.type(text)
  await expect(tabBar(page)).toBeHidden()
}

test.describe("Chat v5 browser contract · first tap on a phone", () => {
  test("Send sends the message", async ({ page }) => {
    const { box, send } = await openChat(page)
    await type(page, box, "sent with one tap")
    await send.tap()
    await expect(page.getByTestId("v5-thread").locator('[data-role="user"]').filter({ hasText: "sent with one tap" })).toHaveCount(1)
    await expect(box).toHaveText("")
  })

  test("Save saves an agent's instructions", async ({ page }) => {
    const { agent } = await fixtureScope(page)
    const saves: string[] = []
    await page.route(new RegExp(`/api/v1/agents/${agent.id}(\\?|$)`), async (route) => {
      if (route.request().method() !== "PATCH") return route.fallback()
      saves.push(route.request().postData() ?? "")
      await route.fulfill({ json: {} })
    })
    await page.goto(`/crews?agent=${agent.slug}&tab=instructions`)
    const box = page.getByRole("main").getByRole("textbox").first()
    await expect(box).toBeVisible({ timeout: 20_000 })
    await type(page, box, "one tap ")
    await page.getByRole("button", { name: /^Save/ }).last().tap()
    await expect.poll(() => saves.length).toBe(1)
    expect(saves[0]).toContain("one tap ")
  })

  for (const end of ["slides off the button", "is cancelled"]) {
    test(`a touch that ${end} sends nothing and does not keep the tab bar away`, async ({ page }) => {
      const { box, send } = await openChat(page)
      await type(page, box, "not sent")
      const at = (await send.boundingBox())!
      const touch = await page.context().newCDPSession(page)
      const finger = { x: at.x + at.width / 2, y: at.y + at.height / 2 }
      await touch.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [finger] })
      if (end === "is cancelled") await touch.send("Input.dispatchTouchEvent", { type: "touchCancel", touchPoints: [] })
      else {
        await touch.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x: finger.x - 200, y: finger.y - 200 }] })
        await touch.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] })
      }
      await expect(box).toHaveText("not sent")
      await box.evaluate((el: HTMLElement) => el.blur())
      await expect.poll(() => typing(page)).toBe(false)
      await expect(tabBar(page)).toBeVisible()
    })
  }
})
