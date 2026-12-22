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
const { html, files, path } = (window as any).FIXTURE
function Dash({ source }: any) { const ref = React.useRef<HTMLIFrameElement>(null); const a = useVersionFiles(ref, source, false)
  const doc = React.useMemo(() => artifactProjectDocument([{ path: "pages/i.html", content: html, media_type: "text/html" }], "pages/i.html", "t", false, undefined, a.files), [a.files])
  return <><iframe ref={ref} sandbox="allow-scripts" srcDoc={doc} style={{ width: 800, height: 500 }} />{a.viewer}</> }
function App() { const [version, setVersion] = React.useState(3); (window as any).setVersion = setVersion
  const source = { workspaceId: "ws", slug: "trip", version, files }
  return <div style={{ position: "relative", width: 800, height: 500 }}>{location.search === "?dashboard" ? <Dash source={source} /> : <ArtifactPreviewFrame title="p" html={html} screens={[path]} path={path} selectMode={false} onSelect={() => {}} onNavigate={() => {}} versionFiles={source} />}</div> }
createRoot(document.getElementById("root")!).render(<App />)`
const bundle = await build({
  stdin: { resolveDir: process.cwd(), loader: "tsx", contents }, bundle: true, format: "esm", splitting: false, write: false, tsconfig: "tsconfig.json", jsx: "automatic",
  define: { "process.env.NODE_ENV": '"production"', "process.env": "{}" }, loader: { ".css": "empty" }, logLevel: "error",
})
let reads = []
const server = createServer(async (req, res) => {
  const url = new URL(req.url, "http://x")
  if (url.pathname === "/") { res.setHeader("content-type", "text/html"); res.end(`<div id="root"></div><script>window.FIXTURE=${JSON.stringify(url.search === "?guide" ? { html: example, files: GUIDE_FILES, path: "index.html" } : { html, files: FILES, path: "pages/i.html" }).replaceAll("<", "\\u003c")}</script><script type="module" src="/app.js"></script>`) }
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
    await page.getByRole("dialog", { name: "a.pdf" }).getByText("Page 1 of 1").waitFor()
    await page.keyboard.press("Escape"); await page.getByRole("dialog").waitFor({ state: "detached" })
    const [download] = await Promise.all([page.waitForEvent("download"), frame.locator("#zip").click()])
    assert.equal(download.suggestedFilename(), "t.zip")
    assert.equal(page.frames()[1].url(), "about:srcdoc")
    reads = []
    await page.evaluate(() => window.setVersion(4))
    await page.waitForTimeout(500)
    if (reads.length) assert.ok(reads.every(read => read.endsWith("@4")), `${mode}: a new version reads its own files`)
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
  await page.getByRole("dialog", { name: "plan.pdf" }).getByText("Page 1 of 1").waitFor()
  await page.close()
  console.log(`${engine}: attached images and file links work`)
} finally { await browser.close(); server.close() }
