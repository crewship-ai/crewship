// @vitest-environment node
import { existsSync } from "node:fs"
import { chromium } from "@playwright/test"
import { expect, it } from "vitest"

it.skipIf(!existsSync(chromium.executablePath()))("keeps the first screen button in place as different App logos load", async () => {
  const browser = await chromium.launch()
  try {
    const page = await browser.newPage()
    await page.setContent(`<style>* { box-sizing: border-box }</style>
      <div class="app-kit"><div class="app-bar">
        <span class="app-logo"></span>
        <nav class="app-nav"><button aria-current="page">First</button><button>Second</button></nav>
      </div></div>`)
    await page.addStyleTag({ path: "components/features/app-kit/app-kit.css" })
    for (const width of [390, 1440]) {
      await page.setViewportSize({ width, height: 800 })
      const boxes = await page.evaluate(async () => {
        const logo = document.querySelector(".app-logo")!
        const button = document.querySelector("button")!
        const position = () => button.getBoundingClientRect().toJSON()
        logo.replaceChildren()
        const measured = [position()]
        for (const [w, h] of [[32, 96], [64, 64], [800, 80]]) {
          const image = new Image()
          const canvas = document.createElement("canvas")
          canvas.width = w
          canvas.height = h
          image.src = canvas.toDataURL()
          logo.replaceChildren(image)
          await image.decode()
          measured.push(position())
        }
        const missing = document.createElement("span")
        missing.className = "app-image-missing"
        logo.replaceChildren(missing)
        for (const alt of ["A long company name ".repeat(12), "VeryLongBrandName".repeat(12)]) {
          missing.textContent = alt + " (picture not available)"
          measured.push(position())
        }
        return measured
      })
      for (const box of boxes.slice(1)) expect(box).toEqual(boxes[0])
      const fallback = page.locator(".app-logo .app-image-missing")
      expect(await fallback.ariaSnapshot()).toContain("VeryLongBrandName".repeat(12) + " (picture not available)")
      expect(await fallback.evaluate(el => el.getBoundingClientRect().right <= document.querySelector("button")!.getBoundingClientRect().left)).toBe(true)
    }
  } finally { await browser.close() }
})
