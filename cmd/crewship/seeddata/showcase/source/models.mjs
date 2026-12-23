// node models.mjs <repository with node_modules> <showcase dir>: the GLB models and their pictures.
import http from "node:http"
import fs from "node:fs"
import path from "node:path"
import { createRequire } from "node:module"
const [root, showcase] = process.argv.slice(2), { chromium } = createRequire(root + "/package.json")("@playwright/test"), here = import.meta.dirname
const APPS = { gearbox: "showroom", "gearbox-parts": "showroom", house: "showroom", island: "showroom", lamp: ["showroom", "product-lamp"], bracket: "part-bracket" }
// Products of the catalogue (kit_pdfs.py) have a picture only.
for (const name of ["shelf", "hook", "cushion"]) APPS[name] = []
const server = http.createServer((q, r) => {
  const name = q.url.split("?")[0], file = name.startsWith("/three/") ? path.join(root, "node_modules", path.normalize(name)) : name === "/" ? here + "/models.html" : ""
  if (!fs.existsSync(file)) { r.writeHead(404); return r.end() }
  r.setHeader("Content-Type", file.endsWith(".js") ? "text/javascript" : "text/html"); r.end(fs.readFileSync(file))
}).listen(0, "127.0.0.1", async () => {
  const browser = await chromium.launch({ args: ["--use-gl=angle", "--use-angle=swiftshader", "--enable-unsafe-swiftshader"] })
  await Promise.all(Object.entries(APPS).map(async ([name, apps]) => {
    const page = await browser.newPage({ viewport: { width: 1200, height: 800 } }); page.on("console", m => m.type() === "error" && console.log(name, m.text().slice(0, 200))); page.on("pageerror", e => console.log(name, e.message))
    await page.goto(`http://127.0.0.1:${server.address().port}/`); await page.waitForFunction("window.ready")
    const glb = Buffer.from(await page.evaluate(n => window.glb(n), name), "base64"), picture = Buffer.from((await page.evaluate(n => window.shot(n, 1200, 800), name)).split(",")[1], "base64")
    for (const app of [apps].flat()) {
      const out = `${showcase}/app/${app}`; fs.mkdirSync(out + "/models", { recursive: true }); fs.mkdirSync(out + "/pictures", { recursive: true })
      fs.writeFileSync(`${out}/models/${name}.glb`, glb); fs.writeFileSync(`${out}/pictures/${name}.jpg`, picture)
    }
    if (![apps].flat().length) { fs.mkdirSync(here + "/pictures", { recursive: true }); fs.writeFileSync(`${here}/pictures/${name}.jpg`, picture) }
    console.log(name, glb.length, picture.length)
  }))
  await browser.close(); server.close()
})
