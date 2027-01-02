// A version's photos and PDFs in the static preview, with the real host component in a real browser.
// Run: node e2e/artifact-version-files.browser.mjs [chromium|webkit|firefox]
import assert from "node:assert/strict"
import { readFile } from "node:fs/promises"
import { createServer } from "node:http"
import { build } from "esbuild"
import * as playwright from "@playwright/test"

const engine = process.argv[2] ?? "chromium"
const PNG = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==", "base64")
const PDF = Buffer.from("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 200 200]>>endobj\ntrailer<</Root 1 0 R>>\n")
const sha = n => String(n).repeat(64)
const file = (path, n, media_type, inline = true) => ({ path, sha256: sha(n), size: 1, media_type, inline })
const FILES = [file("photos/a b.jpg", 1, "image/png"), file("photos/far.png", 2, "image/png"), file("photos/gone.png", 3, "image/png"), file("photos/x.svg", 4, "image/svg+xml"), file("docs/a.pdf", 5, "application/pdf"), file("docs/t.zip", 6, "application/octet-stream", false)]
const GUIDE_FILES = [file("photos/a.jpg", 1, "image/jpeg"), file("photos/b.jpg", 2, "image/jpeg"), file("docs/plan.pdf", 5, "application/pdf")]
// What agents are told to write must be what the preview shows.
const guide = await readFile("internal/artifacts/kindguide/guides/app.md", "utf8")
const example = /```html\n([\s\S]*?)```/.exec(guide.slice(guide.indexOf("## Photos and documents")))[1]
const html = `<!doctype html><title>T</title><h1 id="title">Trip</h1>
  <img id="near" src="../photos/a%20b.jpg" alt="Near"><img id="gone" src="../photos/gone.png" alt="Gone photo"><img id="svg" src="../photos/x.svg" alt="svg"><img id="unlisted" src="../photos/secret.png" alt="unlisted"><img id="escape" src="../../photos/far.png" alt="escape"><img id="forged" data-crewship-file="photos/far.png" alt="forged">
  <a id="pdf" href="../docs/a.pdf">PDF</a> <a id="zip" href="../docs/t.zip">ZIP</a> <a id="unknown" href="../docs/b.pdf">?</a> <a id="fakelink" data-crewship-open="docs/a.pdf">fake</a>
  <div style="height:6000px"></div><img id="far" src="../photos/far.png" alt="Far">`
const contents = `
import * as React from "react"; import { createRoot } from "react-dom/client"
import { ArtifactPreviewFrame } from "./components/features/chat/artifact-context/viewer/artifact-preview-frame"
import { useVersionFiles } from "./components/features/chat/artifact-context/viewer/use-version-files"
import { artifactProjectDocument } from "./lib/pages/artifact-project-preview"
const { html, files, path, select } = (window as any).FIXTURE; const css = [{ path: "pages/s.css", content: "h1{color:rgb(1,2,3)}", media_type: "text/css" }]; (window as any).seen = []
function Dash({ source }: any) { const ref = React.useRef<HTMLIFrameElement>(null); const a = useVersionFiles(ref, source, false)
  const doc = React.useMemo(() => artifactProjectDocument([{ path: "pages/i.html", content: html, media_type: "text/html" }], "pages/i.html", "t", false, undefined, a.files), [a.files])
  return <><iframe ref={ref} sandbox="allow-scripts" srcDoc={doc} style={{ width: 800, height: 500 }} />{a.viewer}</> }
function App() { const [version, setVersion] = React.useState(3); (window as any).setVersion = setVersion
  const source = { workspaceId: "ws", slug: "trip", version, files }
  return <div style={{ position: "relative", width: 800, height: 500 }}>{location.search.includes("dashboard") ? <Dash source={source} /> : <ArtifactPreviewFrame title="p" html={html} files={css} screens={[path, "pages/b.html"]} path={path} selectMode={Boolean(select)} onSelect={item => (window as any).seen.push(item.selector)} onNavigate={item => (window as any).seen.push(item)} versionFiles={source} />}</div> }
createRoot(document.getElementById("root")!).render(<App />)`
const bundle = await build({
  stdin: { resolveDir: process.cwd(), loader: "tsx", contents }, bundle: true, format: "esm", splitting: false, write: false, tsconfig: "tsconfig.json", jsx: "automatic",
  define: { "process.env.NODE_ENV": '"production"', "process.env": "{}" }, loader: { ".css": "empty" }, logLevel: "error",
})
// Names that replace what the preview's own scripts call, on document and on a form around a link.
const METHODS = ["addEventListener", "querySelectorAll", "closest", "getAttribute", "parentNode", "getElementById", "createElement", "documentElement"]
// Read as style text at first and as elements when parsed again. Without a stylesheet, which would add a parse of its own.
const reparsed = `<form><math><mtext></form><form><mglyph><style></math><img name="addEventListener"><input name="getAttribute"></style></mglyph></form></mtext></math></form>`
const hostile = `<!doctype html><title>T</title><link rel="stylesheet" href="s.css"><h1 id="title">Trip</h1><img id="near" src="../photos/a%20b.jpg" alt="Near">
  ${METHODS.map(name => `<img name="${name}" alt=""><img id="${name}" name="x" alt=""><form name="${name}"></form>`).join("")}
  <a id="pdf" href="../docs/a.pdf"><form id="contact"><button type="button" id="inside">PDF</button>${[...METHODS, "id"].map(name => `<input type="hidden" name="${name}"><input type="hidden" id="${name}">`).join("")}</form></a>
  <a id="zip" href="../docs/t.zip">ZIP</a> <a id="screen" href="b.html"><form><input type="hidden" name="getAttribute"><button type="button" id="go">Next</button></form></a>`
let reads = []
const server = createServer(async (req, res) => {
  const url = new URL(req.url, "http://x")
  if (url.pathname === "/") { res.setHeader("content-type", "text/html"); res.end(`<div id="root"></div><script>window.FIXTURE=${JSON.stringify(url.search === "?guide" ? { html: example, files: GUIDE_FILES, path: "index.html" } : url.search.startsWith("?hostile") ? { html: url.search.includes("reparsed") ? hostile.replace(/<link[^>]*>/, "") + reparsed : hostile, files: FILES, path: "pages/i.html", select: url.search.includes("select") } : { html, files: FILES, path: "pages/i.html" }).replaceAll("<", "\\u003c")}</script><script type="module" src="/app.js"></script>`) }
  else if (url.pathname === "/app.js") { res.setHeader("content-type", "text/javascript"); res.end(bundle.outputFiles[0].text) }
  else if (url.pathname.startsWith("/api/v1/pages/")) {
    reads.push(`${url.pathname.split("/").pop()[0]}@${url.searchParams.get("version")}`)
    const id = url.pathname.split("/").pop()
    if (url.pathname !== `/api/v1/pages/trip/artifact/files/${id}` || url.searchParams.get("workspace_id") !== "ws" || id === sha(3)) { res.statusCode = 404; res.end("{}"); return }
    res.setHeader("content-security-policy", "sandbox; default-src 'none'")
    res.end(id === sha(5) ? PDF : id === sha(6) ? "zip" : PNG)
  } else if (url.pathname.startsWith("/pdfjs/")) { try { const body = await readFile(url.pathname.endsWith("worker.min.mjs") ? "node_modules/pdfjs-dist/build/pdf.worker.min.mjs" : `node_modules/pdfjs-dist${url.pathname.slice(6)}`); res.setHeader("content-type", "text/javascript"); res.end(body) } catch { res.statusCode = 404; res.end() } }
  else { if (url.pathname !== "/favicon.ico") reads.push(url.pathname); res.statusCode = 404; res.end() }
}).listen(0, "127.0.0.1")
await new Promise(resolve => server.once("listening", resolve))
// The PDF's page is on the canvas; one page has no page numbers.
const drawn = async dialog => { await dialog.getByText("100%").waitFor(); await dialog.getByRole("status").waitFor({ state: "detached" }); assert.equal(await dialog.getByRole("alert").count(), 0); assert.ok((await dialog.locator("canvas").boundingBox()).height > 100) }
const browser = await playwright[engine].launch()
try {
  for (const mode of ["", "?dashboard"]) {
    reads = []
    const page = await browser.newPage()
    page.setDefaultTimeout(10_000)
    await page.goto(`http://127.0.0.1:${server.address().port}/${mode}`)
    const frame = page.frameLocator("iframe")
    const width = id => frame.locator(`#${id}`).evaluate(node => node.naturalWidth)
    const loaded = async id => { for (let i = 0; i < 50; i++) { if (await width(id)) return; await page.waitForTimeout(100) } assert.fail(`${mode} ${id} did not load`) }
    await loaded("near")
    await page.waitForTimeout(300)
    assert.deepEqual([...reads].sort(), ["1@3", "3@3"], `${mode}: only listed raster images near the screen are read, at the shown version`)
    for (const id of ["gone", "svg", "unlisted", "escape", "forged"]) assert.equal(await width(id), 0, `${mode} ${id}`)
    assert.equal(await frame.locator("#gone").getAttribute("alt"), "Gone photo")
    await frame.locator("#far").scrollIntoViewIfNeeded(); await loaded("far")
    assert.deepEqual([...reads].sort(), ["1@3", "2@3", "3@3"])
    // Only a person's click opens a file.
    await frame.locator("#pdf").evaluate(node => node.click()); await page.waitForTimeout(300)
    assert.equal(await page.getByRole("dialog").count(), 0, `${mode}: a scripted click opens nothing`)
    for (const id of ["unknown", "fakelink"]) await frame.locator(`#${id}`).click()
    assert.equal(await page.getByRole("dialog").count(), 0)
    await frame.locator("#pdf").focus(); await page.keyboard.press("Enter")
    await drawn(page.getByRole("dialog", { name: "a.pdf" }))
    await page.keyboard.press("Escape"); await page.getByRole("dialog").waitFor({ state: "detached" })
    // Focus moves back just after the dialog leaves the page.
    await page.waitForFunction(() => document.activeElement?.tagName === "IFRAME", undefined, { timeout: 2000 }).catch(async () => assert.fail(`${mode}: focus is on ${await page.evaluate(() => document.activeElement?.outerHTML.slice(0, 200))}`))
    await page.setViewportSize({ width: 390, height: 844 })
    await frame.locator("#pdf").focus(); await page.keyboard.press("Enter")
    const sheet = page.getByRole("dialog", { name: "a.pdf" })
    await drawn(sheet)
    for (const name of ["Download", "Close"]) assert.ok(await sheet.getByRole("button", { name, exact: true }).first().isVisible(), `${mode}: ${name} on a phone`)
    if (process.env.VERSION_FILES_SHOT && !mode) await page.screenshot({ path: process.env.VERSION_FILES_SHOT })
    await sheet.getByRole("button", { name: "Close", exact: true }).first().click(); await sheet.waitFor({ state: "detached" })
    await page.setViewportSize({ width: 1280, height: 720 })
    const [download] = await Promise.all([page.waitForEvent("download"), frame.locator("#zip").click()])
    assert.equal(download.suggestedFilename(), "t.zip")
    assert.equal(page.frames()[1].url(), "about:srcdoc")
    reads = []
    await page.evaluate(() => window.setVersion(4))
    await page.waitForTimeout(500)
    if (reads.length) assert.ok(reads.every(read => read.endsWith("@4")), `${mode}: a new version reads its own files`)
    await page.close()
  }
  for (const mode of ["?hostile", "?hostile-reparsed", "?hostile-dashboard", "?hostile-dashboard-reparsed", "?hostile-select", "?hostile-select-reparsed"]) {
    const page = await browser.newPage()
    page.setDefaultTimeout(10_000)
    const errors = []
    page.on("pageerror", error => errors.push(error.message))
    await page.goto(`http://127.0.0.1:${server.address().port}/${mode}`)
    const frame = page.frameLocator("iframe")
    const near = frame.locator("#near")
    for (let i = 0; i < 50 && !(await near.evaluate(node => node.naturalWidth)); i++) await page.waitForTimeout(100)
    assert.ok(await near.evaluate(node => node.naturalWidth), `${mode}: the image loads`)
    if (mode.includes("select")) {
      await frame.locator("#title").click(); await frame.locator("#contact").evaluate(node => node.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true })))
      await page.waitForFunction(() => window.seen.length === 2)
      assert.deepEqual(await page.evaluate(() => window.seen), ["#title", "#contact"], `${mode}: comments anchor as before`)
    } else {
      // The dashboard document drops the forms' own markup rules differently; its links are covered by #zip.
      if (!mode.includes("dashboard")) {
        if (mode === "?hostile") assert.equal(await frame.locator("#title").evaluate(node => getComputedStyle(node).color), "rgb(1, 2, 3)", "the project's stylesheet applies")
        await frame.locator("#go").evaluate(node => { node.parentElement.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true })) })
        await page.waitForFunction(() => window.seen.includes("pages/b.html"))
        const kept = await frame.locator("#contact").evaluate(node => { const event = new MouseEvent("click", { bubbles: true, cancelable: true }); node.dispatchEvent(event); return event.defaultPrevented })
        assert.equal(kept, true, "a click inside a link never leaves the preview")
      }
      reads = []; let downloads = 0; page.on("download", () => downloads++)
      await frame.locator("#zip").dblclick(); await page.waitForTimeout(700)
      assert.deepEqual([downloads, reads.length], [1, 1], `${mode}: a double click downloads once`)
    }
    assert.equal(page.frames()[1].url(), "about:srcdoc")
    assert.deepEqual(errors, [], mode)
    await page.close()
  }
  const page = await browser.newPage()
  page.setDefaultTimeout(10_000)
  await page.goto(`http://127.0.0.1:${server.address().port}/?guide`)
  const frame = page.frameLocator("iframe")
  for (const id of ["artifact-photo-a", "artifact-photo-b"]) {
    const image = frame.locator(`#${id} img`)
    for (let i = 0; i < 50 && !(await image.evaluate(node => node.naturalWidth)); i++) await page.waitForTimeout(100)
    assert.ok(await image.evaluate(node => node.naturalWidth), `guide example: ${id}`)
  }
  await frame.getByRole("link", { name: "Travel plan (PDF)" }).click()
  await drawn(page.getByRole("dialog", { name: "plan.pdf" }))
  await page.close()
  console.log(`${engine}: attached images and file links work`)
} finally { await browser.close(); server.close() }
