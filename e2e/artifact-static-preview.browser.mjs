// The static App preview in a real browser: author code never runs, nothing is loaded, and the host's
// own link and select bridge still works. Run: node e2e/artifact-static-preview.browser.mjs [chromium|webkit|firefox]
import assert from "node:assert/strict"
import { createServer } from "node:http"
import { build } from "esbuild"
import * as playwright from "@playwright/test"

const engine = process.argv[2] ?? "chromium"
const bundle = await build({
  stdin: { resolveDir: process.cwd(), loader: "ts", contents: `import { buildPreviewDocument, inlineProjectAssets } from "./components/features/chat/artifact-context/viewer/element-select"; Object.assign(window, { buildPreviewDocument, inlineProjectAssets })` },
  bundle: true, format: "iife", write: false, tsconfig: "tsconfig.json",
})
const requests = []
const server = createServer((req, res) => {
  requests.push(req.url)
  // The product's own page policy: inline scripts are allowed there, so only the preview's policy can stop them.
  if (req.url === "/") { res.setHeader("content-type", "text/html"); res.setHeader("content-security-policy", "script-src 'self' 'unsafe-inline'"); res.end('<script src="/app.js"></script>') }
  else if (req.url === "/app.js") { res.setHeader("content-type", "text/javascript"); res.end(bundle.outputFiles[0].text) }
  else { res.statusCode = 404; res.end() }
}).listen(0, "127.0.0.1")
await new Promise(resolve => server.once("listening", resolve))
const origin = `http://127.0.0.1:${server.address().port}`
const browser = await playwright[engine].launch()
try {
  const page = await browser.newPage()
  await page.goto(origin)
  const hostile = `<!doctype html><html><head><title>T</title><link rel="stylesheet" href="styles.css"><meta http-equiv="refresh" content="0;url=${origin}/refresh"><base href="${origin}/base/">
    <script>parent.postMessage("author-ran","*")</script><script src="script.js"></script></head><body onload="parent.postMessage('author-ran','*')">
    <h1 id="title" onclick="parent.postMessage('author-ran','*')">Kept</h1><button id="js" onclick="parent.postMessage('author-ran','*')">Do it</button>
    <a id="next" href="next.html">Next</a><a id="bad" href="javascript:parent.postMessage('author-ran','*')">bad</a>
    <a id="out" href="${origin}/html-link">out</a><a id="slashes" href="/\\127.0.0.1:${server.address().port}/slashes">slashes</a>
    <svg width="60" height="30"><a id="svg-xlink" xlink:href="${origin}/svg-xlink"><rect width="60" height="30" /></a></svg>
    <svg width="60" height="30"><a id="svg-href" href="${origin}/svg-href"><rect width="60" height="30" /></a></svg>
    <svg width="60" height="30"><a id="svg-next" xlink:href="next.html"><rect width="60" height="30" /></a></svg>
    <img id="map-image" usemap="#map" width="60" height="30" alt="map" src="data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA="><map name="map"><area id="area" shape="rect" coords="0,0,60,30" href="${origin}/area" alt="area"></map>
    <a id="fragment" href="#bottom">down</a><a id="nbsp" href="&nbsp;#x">nbsp</a>
    <svg width="0" height="0"><symbol id="icon" viewBox="0 0 10 10"><rect width="10" height="10" /></symbol></svg><svg width="40" height="40"><use id="icon-use" href="#icon" width="40" height="40" /><use id="icon-out" href="${origin}/sprite.svg#icon" /></svg>
    <svg width="20" height="20"><image id="svg-image" width="20" height="20" href="data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=" /></svg>
    <img id="data-image" alt="d" src="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="><input id="field" value="kept"><select id="choice"><option>One</option></select>
    <p id="noscript-host">Shown<noscript>hidden words</noscript></p>
    <math><mi id="math" href="${origin}/math">x</mi></math>
    <iframe srcdoc="<script>parent.parent.postMessage('author-ran','*')</script>"></iframe><svg><script>parent.postMessage("author-ran","*")</script></svg>
    <img src="${origin}/leak.png" onerror="parent.postMessage('author-ran','*')"><form action="${origin}/form"><button id="send">Send</button></form><div style="height:3000px"></div><p id="bottom">Bottom</p></body></html>`
  const source = await page.evaluate(({ hostile }) => {
    window.messages = []; window.strays = []
    // Only the preview's own window may talk to the host; anything else (a nested frame) is kept apart, not lost.
    addEventListener("message", event => {
      const preview = document.querySelector("iframe")?.contentWindow
      if (!preview || event.source !== preview) { window.strays.push(event.data); return }
      window.messages.push(event.data)
    })
    const files = [{ path: "styles.css", media_type: "text/css", content: "h1{color:rgb(1, 2, 3);background:url(/bg.png)}" }, { path: "script.js", media_type: "text/javascript", content: 'parent.postMessage("author-ran","*")' }]
    window.show = (selectMode, transform = html => html) => {
      document.querySelector("iframe")?.remove()
      const frame = document.createElement("iframe"); frame.sandbox = "allow-scripts"
      const html = window.buildPreviewDocument(window.inlineProjectAssets(hostile, "index.html", files), { selectMode, screens: ["index.html", "next.html"], path: "index.html" })
      frame.srcdoc = transform(html)
      document.body.append(frame); return frame.srcdoc
    }
    return window.show(false)
  }, { hostile })
  assert.doesNotMatch(source, /author-ran|onload=|onerror=|onclick=|javascript:|http-equiv="refresh"|<iframe|<base/)
  const frame = page.frameLocator("iframe")
  await frame.locator("#title").waitFor()
  assert.equal(await frame.locator("#title").evaluate(node => getComputedStyle(node).color), "rgb(1, 2, 3)", "the project's own stylesheet applies")
  for (const id of ["title", "js", "send"]) await frame.locator(`#${id}`).click()
  const LINKS = ["bad", "out", "slashes", "svg-xlink", "svg-href", "area", "math", "fragment", "nbsp"]
  const press = async raw => {
    for (const id of LINKS) {
      // An area has no box of its own: its image takes the click.
      await frame.locator(id === "area" ? "#map-image" : `#${id}`).click({ force: true })
      await frame.locator(`#${id}`).evaluate(node => { node.setAttribute("tabindex", "0"); node.focus() })
      await page.keyboard.press("Enter")
      await frame.locator(id === "area" ? "#map-image" : `#${id}`).click({ force: true, button: "middle" })
    }
    await page.waitForTimeout(300)
    assert.deepEqual(page.frames().slice(1).map(child => child.url()), ["about:srcdoc"], `${raw}: the frame stayed on its own document`)
    assert.equal(await frame.locator("#title").textContent(), "Kept")
    assert.equal(page.context().pages().length, 1, `${raw}: no tab was opened`)
  }
  await press("cleaned")
  await frame.locator("#title").scrollIntoViewIfNeeded(); await frame.locator("#fragment").click()
  await frame.locator("body").evaluate(() => new Promise(resolve => setTimeout(resolve, 200)))
  assert.ok(await frame.locator("#bottom").evaluate(node => node.getBoundingClientRect().top < innerHeight), "a link inside the page scrolls to its target")
  const look = await frame.locator("body").evaluate(() => ({ icon: document.getElementById("icon-use").getBoundingClientRect().width > 0, out: document.getElementById("icon-out").getAttribute("href"),
    svgImage: document.getElementById("svg-image").getAttribute("href")?.slice(0, 14), image: document.getElementById("data-image").naturalWidth, field: document.getElementById("field").value, choice: document.getElementById("choice").value }))
  assert.deepEqual(look, { icon: true, out: null, svgImage: "data:image/gif", image: 1, field: "kept", choice: "One" }, "icons, pictures and form fields stay; an external sprite does not")
  for (const id of ["next", "svg-next"]) {
    await page.evaluate(() => { window.messages = window.messages.filter(message => message === "author-ran") })
    await frame.locator(`#${id}`).click()
    await page.waitForFunction(() => window.messages.some(message => message?.type === "crewship-artifact-navigate" && message.path === "next.html"))
  }
  // The click bridge must hold by itself too: put the links back behind the cleaning.
  await frame.locator("body").evaluate((_, base) => {
    for (const id of ["out", "svg-href", "area", "math"]) document.getElementById(id).setAttribute("href", `${base}/raw-${id}`)
    document.getElementById("nbsp").setAttribute("href", "\u00a0#x")
    document.getElementById("svg-xlink").setAttributeNS("http://www.w3.org/1999/xlink", "xlink:href", `${base}/raw-xlink`)
  }, origin)
  await press("bridge alone")
  await frame.locator("#next").click()
  await page.waitForFunction(() => window.messages.some(message => message?.type === "crewship-artifact-navigate"))
  await page.evaluate(() => window.show(true))
  await frame.locator("#title").click()
  await page.waitForFunction(() => window.messages.some(message => message?.type === "crewship-artifact-select" && message.selector === "#title" && message.quote === "Kept"))
  await page.waitForTimeout(500)
  assert.equal((await page.evaluate(() => [...window.messages, ...window.strays])).includes("author-ran"), false, "no author code ran")
  // The policy alone must hold too, should the cleaning ever miss something.
  // Prepare the probe before mounting the frame so two srcdoc navigations cannot race.
  await page.evaluate(() => window.show(false, clean => clean.replace("</body>", '<script>parent.postMessage("author-ran","*")</script><img id="policy-probe" src=x onerror="parent.postMessage(\'author-ran\',\'*\')"></body>')))
  await frame.locator("#title").waitFor()
  // The frame's load event follows the image error. Queue a message behind any author messages.
  await frame.locator("#policy-probe").evaluate(() => {
    const done = () => parent.postMessage("policy-probe-complete", "*")
    if (document.readyState === "complete") done()
    else window.addEventListener("load", done, { once: true })
  })
  await page.waitForFunction(() => window.messages.includes("policy-probe-complete"))
  assert.equal((await page.evaluate(() => [...window.messages, ...window.strays])).includes("author-ran"), false, "the document policy blocks author code by itself")
  assert.deepEqual(requests.filter(url => !["/", "/app.js", "/favicon.ico"].includes(url)), [], "nothing was requested")
  console.log(`${engine}: static preview is inert; links and element select work`)
} finally { await browser.close(); server.close() }
