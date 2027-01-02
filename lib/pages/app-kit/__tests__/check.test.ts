import { readdirSync, readFileSync } from "node:fs"
import path from "node:path"
import { describe, expect, it } from "vitest"
import { attachedPath, checkApp, type AppBlock } from "../check"

const EXAMPLES = path.join(process.cwd(), "internal/artifacts/appkit/testdata")
const json = (name: string, content: string) => ({ path: name, content, media_type: "application/json" })
const DATA = json("dashboard.json", `{"schema_version":1,"collections":["deals","totals"]}`)
const HEADING = { id: "h", type: "heading", text: "a", level: 1 }
const source = (blocks: unknown[], more: object = {}) => JSON.stringify({ schema_version: 1, title: "T", screens: [{ id: "s", title: "S", blocks }], ...more })
const check = (content: string) => checkApp([json("app.json", content), DATA])
const drawn = (blocks: unknown[]) => { const { app, problems } = check(source(blocks)); return { blocks: app?.screens[0].blocks, problems } }

describe("the examples the server checks too", () => {
  const saved = readdirSync(path.join(EXAMPLES, "v1"))
  it.each(saved)("draws every block of the saved App %s", name => {
    const files = ["app.json", "dashboard.json"].map(file => json(file, readFileSync(path.join(EXAMPLES, "v1", name, file), "utf8")))
    const { app, problems } = checkApp(files)
    expect(problems).toEqual([])
    // Nothing is lost on the way from the file to what is drawn.
    const { schema_version: _, ...declared } = JSON.parse(files[0].content)
    expect(app).toEqual({ lang: "en", ...declared })
  })

  const refused = JSON.parse(readFileSync(path.join(EXAMPLES, "refused.json"), "utf8")) as { name: string; block: unknown; at: string }[]
  it.each(refused)("refuses at the same place: $name", ({ block, at }) => {
    const result = drawn([block, { ...HEADING, id: "after" }])
    expect(result.problems[0]).toBe(at)
    expect(result.blocks).toEqual([{ type: "invalid" }, { ...HEADING, id: "after" }])
  })
})

it("accepts an ID that starts with a digit and an empty alt on a decorative picture", () => {
  expect(drawn([{ ...HEADING, id: "2026-sales" }, { id: "x", type: "hero", title: "H", image: { file: "a.png", alt: "", decorative: true } }]).problems).toEqual([])
})

describe("what a problem costs", () => {
  it("keeps the blocks around a bad one inside a container", () => {
    const section = { id: "a", type: "section", blocks: [HEADING, { id: "b", type: "iframe" }] }
    expect(drawn([section]).blocks).toEqual([{ ...section, blocks: [HEADING, { type: "invalid" }] }])
  })
  it("keeps the content of an App with a bad theme", () => {
    const { app } = check(source([HEADING], { theme: { accent: "red;background:url(//x)" } }))
    expect(app?.theme).toEqual({})
    expect(check(source([HEADING], { lang: "xx" }))).toMatchObject({ app: { lang: "en" }, problems: ["lang"] })
    expect(check(source([HEADING], { lang: "cs" }))).toMatchObject({ app: { lang: "cs" }, problems: [] })
    expect(app?.screens[0].blocks).toEqual([HEADING])
  })
  it("refuses a file that is not an App", () => {
    const good = source([HEADING])
    expect(check(good).app).not.toBeNull()
    for (const bad of ["{", "[]", "null", `${good}{}`, good.replace(`"title":"T"`, `"title":"T","title":"U"`), good.replace(`"title":"T"`, `"title":"T","tit\\u006ce":"U"`), good.replace(`"text":"a"`, `"text":"\\ud800"`),
      good.replace(`"schema_version":1`, `"schema_version":"1"`), good.replace(`"title":"T"`, `"title":"T","__proto__":{}`), good.replace(`"title":"S"`, `"title":"S","roles":[]`), source([HEADING], { title: "a".repeat(131072) })]) {
      expect(check(bad), bad.slice(0, 80)).toMatchObject({ app: null, newer: false })
    }
  })
  it("says that a later format is newer and reads nothing else in it", () => {
    expect(check(`{"schema_version":2,"pages":[]}`)).toEqual({ app: null, newer: true, problems: ["schema_version"] })
  })
  it("refuses scripts, another media type and an invalid dashboard.json", () => {
    const app = json("app.json", source([HEADING]))
    expect(checkApp([app]).app).not.toBeNull()
    for (const files of [[app, json("interactive.json", "{}")], [app, json("deck.json", "{}")], [app, { path: "index.html", content: "", media_type: "text/html" }], [app, { path: "old/Page.HTM", content: "", media_type: "text/plain" }], [app, { path: "page", content: "", media_type: "text/html; charset=utf-8" }], [{ ...app, media_type: "text/html" }], [app, json("dashboard.json", "{}")], [app, app], []]) expect(checkApp(files).app).toBeNull()
  })
})

describe("limits", () => {
  const many = (from: number, count: number) => Array.from({ length: count }, (_, index) => ({ ...HEADING, id: `h${from + index}` }))
  const invalid = (blocks: AppBlock[] | undefined) => blocks?.filter(block => block.type === "invalid").length
  it("leaves out blocks over the limit of a screen, nested ones included", () => {
    expect(invalid(drawn(many(0, 60)).blocks)).toBe(0)
    const [section] = drawn([{ id: "a", type: "section", blocks: many(0, 60) }]).blocks as { blocks: AppBlock[] }[]
    expect(invalid(section.blocks)).toBe(1)
  })
  it("leaves out a container nested too deep", () => {
    const nest = (depth: number): unknown => depth ? { id: `n${depth}`, type: "section", blocks: [nest(depth - 1)] } : HEADING
    expect(drawn([nest(3)]).problems).toEqual([])
    expect(drawn([nest(4)]).problems).toEqual(["screens[0].blocks[0].blocks[0].blocks[0].blocks[0]"])
  })
})

it("takes only the path of an attached file", () => {
  for (const good of ["a.jpg", "photos/a b.jpg", "photos/ž.jpg", "a..b/c.png", "docs/Plan: spring.pdf"]) expect(attachedPath(good), good).toBe(true)
  for (const bad of ["", "/a.jpg", "../a.jpg", "a/../b.jpg", "a/", "./a.jpg", "a\\b.jpg", "a.jpg?x", "a.jpg#x", "data:image/png", "HTTPS://x/a.jpg", "a\u202eb.jpg", "a\nb.jpg", `${"a".repeat(513)}`, 1, null]) expect(attachedPath(bad), String(bad)).toBe(false)
})
