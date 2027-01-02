// The Crewship logo as pictures: node logo.mjs <checkout with node_modules> <showcase dir>
import { createRequire } from "node:module"
import fs from "node:fs"
const [root, showcase] = process.argv.slice(2), repo = showcase + "/../../../.."
const { chromium } = createRequire(root + "/package.json")("@playwright/test")
const icon = fs.readFileSync(repo + "/app/icon.svg", "utf8"), font = fs.readFileSync(repo + "/public/fonts/manrope/ManropeVariable-latin.woff2").toString("base64")
const browser = await chromium.launch(), page = await browser.newPage({ viewport: { width: 700, height: 200 } }), out = showcase + "/source/pictures"
await page.setContent(`<style>@font-face{font-family:M;src:url(data:font/woff2;base64,${font});font-weight:200 800}body{margin:0}span{display:inline-flex;align-items:center;gap:20px;font:600 74px/1 M;letter-spacing:-.045em;color:#0c0c0d;padding:2px 8px 2px 2px}svg{width:92px;height:92px;display:block}</style><span>${icon}Crewship</span>`)
await page.evaluate(() => document.fonts.ready)
await page.locator("span").screenshot({ path: out + "/crewship.png", omitBackground: true })
await page.locator("svg").screenshot({ path: out + "/crewship-icon.png", omitBackground: true })
await browser.close()
