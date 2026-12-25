// @vitest-environment node
import { readFileSync } from "node:fs"
import path from "node:path"
import { gzipSync } from "node:zlib"
import { build, type Rollup } from "vite"
import { beforeAll, describe, expect, it, vi } from "vitest"

/** What a phone loads before the first screen, compressed. React DOM alone is most of it. */
const FIRST_LOAD_LIMIT = 90 * 1024
/** The App itself without charts, 3D and PDF, fetched after Open. */
const APP_LIMIT = 125 * 1024
/** The member's side: its sign-in, its API client and the frame of the signed-in app. */
const MEMBER_ONLY = /\/(hooks\/use-auth|lib\/api-fetch|components\/providers|components\/layout\/|app\/)|\/node_modules\/next\//

let output: Rollup.RollupOutput["output"]
beforeAll(async () => {
  // Vitest's own "test" would bundle the development build of React.
  vi.stubEnv("NODE_ENV", "production")
  const result = await build({ configFile: path.resolve("vite.client-page.config.ts"), logLevel: "silent", build: { write: false } })
  vi.unstubAllEnvs()
  output = (Array.isArray(result) ? result[0] : result as Rollup.RollupOutput).output
})
const textOf = (file: Rollup.OutputChunk | Rollup.OutputAsset) => file.type === "chunk" ? file.code : file.source
const html = () => String(textOf(output.find(file => file.fileName === "index.html")!))

describe("the build of the client page", () => {
  it("has every file under /c/ and no inline code", () => {
    const addresses = [...html().matchAll(/(?:src|href)="([^"]*)"/g)].map(match => match[1]).filter(address => address !== "data:,")
    expect(addresses.length).toBeGreaterThan(1)
    for (const address of addresses) expect(address).toMatch(/^\/c\/assets\/[^/]+$/)
    expect(html()).not.toMatch(/<style|<script(?![^>]*\ssrc=)|\sstyle=|\son\w+=/)
    for (const file of output) if (file.fileName.endsWith(".css")) {
      for (const [, address] of String(textOf(file)).matchAll(/url\(["']?([^"')]*)/g)) expect(address).toMatch(/^\/c\/assets\//)
    }
  })

  it("asks for nothing outside /c/ and /api/v1/client/, which a proxy may leave as the only open paths", () => {
    // Written by the libraries: names in a file format, a check of an address, or text of an error.
    const names = /^https?:\/\/(\$\{|www\.w3\.org|react\.dev\/errors|foo\.bar|example\.com)/
    // Where the parts of PDF.js are for members; the client page always gives its own place.
    const members = ["/pdfjs/"]
    const strings = output.flatMap(file => file.type === "chunk" ? [...file.code.matchAll(/["'`]((?:https?:\/\/|\/(?=[a-z_]))[^"'`\s]*)/g)].map(match => match[1]) : [])
    expect(strings).toContain("/c/")
    expect(strings.filter(address => !/^\/(c|api\/v1\/client)\//.test(address) && !names.test(address) && !members.includes(address))).toEqual([])
    expect(readFileSync("components/features/client-page/client-app.tsx", "utf8")).toContain('assets: "/c/pdfjs/"')
  })

  it("has no code of the member's sign-in", () => {
    const modules = output.flatMap(file => file.type === "chunk" ? file.moduleIds : [])
    expect(modules.some(id => id.endsWith("client-page/api.ts"))).toBe(true)
    const root = path.resolve(".")
    expect(modules.map(id => id.replace(root, "")).filter(id => MEMBER_ONLY.test(id))).toEqual([])
  })

  it("reads sizes of text as the signed-in app does", () => {
    const sizes = (file: string) => new Map([...readFileSync(file, "utf8").matchAll(/(--typo-[a-z-]+):\s*([^;]+);/g)].map(match => [match[1], match[2]]))
    const theirs = sizes("app/globals.css"), ours = sizes("components/features/client-page/client-app.css")
    expect(ours.size).toBeGreaterThan(0)
    for (const [name, value] of ours) expect(value, name).toBe(theirs.get(name))
  })

  const sizeOf = (start: string[], without = new Set<string>()) => {
    const wanted = new Set(start)
    // What the first script imports is loaded with it.
    for (const name of wanted) {
      const file = output.find(item => item.fileName === name)
      if (file?.type === "chunk") file.imports.forEach(item => wanted.add(item))
    }
    return { files: wanted, size: output.filter(file => wanted.has(file.fileName) && !without.has(file.fileName)).reduce((sum, file) => sum + gzipSync(textOf(file)).length, 0) }
  }
  it("stays small enough for a phone", () => {
    const first = sizeOf([...html().matchAll(/\/c\/(assets\/[^"]+)/g)].map(match => match[1]))
    const size = first.size + gzipSync(html()).length
    console.info(`client page, first load: ${(size / 1024).toFixed(1)} KiB gzip`)
    expect(size).toBeLessThan(FIRST_LOAD_LIMIT)
    const app = sizeOf(output.filter(file => /\/(client-app|session)-/.test(file.fileName)).map(file => file.fileName), first.files)
    console.info(`client page, the App: ${(app.size / 1024).toFixed(1)} KiB gzip`)
    expect(app.size).toBeGreaterThan(0)
    expect(app.size).toBeLessThan(APP_LIMIT)
    // The windows of a picture and of a file come when one is opened; a client adds no photos.
    const code = output.flatMap(file => file.type === "chunk" && (first.files.has(file.fileName) || app.files.has(file.fileName)) ? file.moduleIds : [])
    expect(code.filter(id => /\/(picture-viewer|add-photos|photo-queue|shrink-photo|client-file-window|pdf-canvas)\.tsx?/.test(id))).toEqual([])
    for (const heavy of ["three", "pdfjs-dist"]) expect(output.filter(file => first.files.has(file.fileName) || app.files.has(file.fileName)).some(file => file.type === "chunk" && file.moduleIds.some(id => id.includes(`/node_modules/${heavy}/`))), heavy).toBe(false)
  })
})
