// Notifications in a real browser never cover the page's save bar.
// The product's save bar, Toaster and stylesheet run on a page with a dock under the pane.
// Run: node e2e/save-bar-toasts.browser.mjs
import { build } from "esbuild"
import { chromium } from "@playwright/test"
import tailwind from "@tailwindcss/postcss"
import postcss from "postcss"
import assert from "node:assert/strict"
import { mkdtemp, readFile, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"

const output = await mkdtemp(join(tmpdir(), "crewship-save-bar-toasts-"))
let browser
try {
  await build({
    entryPoints: ["e2e/save-bar-toasts.fixture.tsx"], bundle: true, outfile: join(output, "bundle.js"), platform: "browser", format: "esm", jsx: "automatic",
    alias: { "@": process.cwd() }, logLevel: "error", define: { "process.env": JSON.stringify({ NODE_ENV: "production" }) },
    plugins: [{ name: "router", setup(b) {
      b.onResolve({ filter: /^next\/navigation$/ }, () => ({ path: "router", namespace: "router" }))
      b.onLoad({ filter: /.*/, namespace: "router" }, () => ({ loader: "js", contents: "export const useRouter = () => ({ push() {} })" }))
    } }],
  })
  const script = await readFile(join(output, "bundle.js"), "utf8")
  const { css } = await postcss([tailwind()]).process(await readFile("app/globals.css", "utf8"), { from: "app/globals.css" })
  browser = await chromium.launch()

  for (const [name, options] of Object.entries({
    desktop: { viewport: { width: 1440, height: 950 } },
    "narrow window": { viewport: { width: 800, height: 600 } },
    "large phone": { viewport: { width: 700, height: 900 }, hasTouch: true, isMobile: true },
    phone: { viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true },
  })) {
    const page = await browser.newPage(options)
    page.on("pageerror", (error) => { throw error })
    await page.setContent('<!doctype html><html lang="en"><meta name="viewport" content="width=device-width"><body><div id="root"></div></body></html>')
    await page.addStyleTag({ content: css })
    await page.addScriptTag({ content: script, type: "module" })
    const bar = page.getByRole("region", { name: "Unsaved changes" })
    await bar.waitFor()

    // The lowest edge of the notifications, once they stopped moving.
    const toasts = async (count) => {
      await page.waitForFunction((n) => document.querySelectorAll('[data-sonner-toast][data-mounted="true"]').length === n, count)
      await page.waitForTimeout(700)
      const boxes = await page.locator("[data-sonner-toast]").evaluateAll((all) => all.map((t) => t.getBoundingClientRect().bottom))
      return Math.max(...boxes)
    }
    const clear = async (what, count) => {
      const [low, box] = [await toasts(count), await bar.boundingBox()]
      assert.ok(low <= box.y, `${name}, ${what}: a notification reaches ${low}, the save bar starts at ${box.y}`)
    }

    await page.evaluate(() => { for (const n of [1, 2]) window.toast.info(`New agent: @agent-${n}`, { duration: Infinity }) })
    await page.evaluate(() => window.toast.error("Could not save agent: the server refused it, and it says so in a sentence long enough to wrap on a phone."))
    await clear("three at once", 3)
    await page.getByRole("button", { name: "Save", exact: true }).click({ timeout: 2000 })
    assert.equal(await page.getByTestId("saved").textContent(), "1", `${name}: Save was not pressed`)

    // A dock opened under the pane lifts the bar, and the notifications with it.
    if (options.viewport.width >= 768) {
      await page.evaluate(() => window.setDock(240))
      await clear("dock open", 3)
      await page.evaluate(() => window.setDock(37))
    }

    // Without the bar they sit in their corner again.
    await page.evaluate(() => window.setDirty(false))
    await bar.waitFor({ state: "detached" })
    const gap = options.viewport.height - await toasts(3)
    if (options.viewport.width >= 768) assert.ok(gap <= 25, `${name}: the notifications stay ${gap}px up without a save bar`)
    await page.close()
    console.log(`ok ${name}`)
  }
} finally {
  await browser?.close()
  await rm(output, { recursive: true, force: true })
}
