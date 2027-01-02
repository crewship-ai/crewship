// Opens an App made of blocks the way a customer does: signs in on the login
// page, fills in the form, loads the App again and finds the value. Once on a
// computer and once at the width of a phone. smoke-customer-image.sh runs it.
//
// CUSTOMER_IMAGE_PASSWORD=… node scripts/ci/customer-image/app.mjs URL EMAIL PAGE_ID WORKSPACE_ID
import assert from "node:assert/strict"
import { chromium } from "@playwright/test"

const [base, email, page, workspace] = process.argv.slice(2)
const password = process.env.CUSTOMER_IMAGE_PASSWORD
assert.ok(base && email && page && workspace && password, "usage: app.mjs URL EMAIL PAGE_ID WORKSPACE_ID with CUSTOMER_IMAGE_PASSWORD")
const SIZES = {
  computer: { viewport: { width: 1440, height: 900 } },
  phone: { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true },
}

const browser = await chromium.launch()
const saved = []
try {
  for (const [name, options] of Object.entries(SIZES)) {
    const context = await browser.newContext({ ...options, locale: "en-US" })
    const tab = await context.newPage()
    tab.setDefaultTimeout(30_000)
    const problems = []
    tab.on("pageerror", error => problems.push(error.message))
    tab.on("response", answer => { if (answer.status() >= 500) problems.push(`${answer.status()} ${new URL(answer.url()).pathname}`) })
    try {
      await tab.goto(`${base}/login`)
      await tab.getByLabel(/email/i).fill(email)
      await tab.getByLabel("Password", { exact: true }).fill(password)
      await tab.getByRole("button", { name: /sign in|log in/i }).click()
      await tab.waitForURL(url => !url.pathname.startsWith("/login"))

      const address = `${base}/artifacts/${page}?workspace_id=${workspace}`
      const app = tab.locator(".app-kit")
      // The block draws a table on a computer and a card per row on a phone.
      const shown = value => app.getByText(value, { exact: true }).filter({ visible: true }).first()
      const house = `House from a ${name}`
      await tab.goto(address)
      await app.getByLabel(/House/).fill(house)
      await app.getByLabel("People").fill("4")
      await app.getByRole("button", { name: "Save visit" }).click()
      await app.getByText("Saved.", { exact: true }).waitFor()
      saved.push(house)

      await tab.reload()
      // Also what the other size saved: the value is on the server, not in the browser.
      for (const value of saved) await shown(value).waitFor()
      assert.equal(await app.getByLabel(/House/).inputValue(), "", "the form is empty after loading again")
      assert.ok(await tab.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "the page does not scroll sideways")
      assert.deepEqual(problems, [])
      console.log(`App verified on a ${name}: "${house}" is there after loading again`)
    } catch (error) {
      // What the page says, without the address bar or any header.
      console.error(`App on a ${name} at ${new URL(tab.url()).pathname}:`, problems, (await tab.locator("body").innerText().catch(() => "")).slice(0, 1500))
      throw error
    } finally {
      await context.close()
    }
  }
} finally {
  await browser.close()
}
