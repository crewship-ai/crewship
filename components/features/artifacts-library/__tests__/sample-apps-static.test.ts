// The sample Apps show real numbers also where their code cannot run: what is
// written in their HTML is exactly what their own script draws from the sample data.
import { readFileSync } from "node:fs"
import path from "node:path"
import { afterEach, describe, expect, it, vi } from "vitest"

const art = (name: string) => JSON.parse(readFileSync(path.join(process.cwd(), "cmd/crewship/seeddata/showcase/art", `${name}.json`), "utf8"))
const text = (id: string) => document.getElementById(id)!.innerHTML.replace(/\u00a0|&nbsp;/g, " ")

afterEach(() => { vi.useRealTimers(); document.body.innerHTML = "" })

describe("sample Apps without their code", () => {
  it.each([
    ["m-roi", null, ["hv", "cv", "pv", "save", "net", "pay"], "14,451"],
    ["m-dash", "data-pipeline", ["total", "weighted", "won", "count", "bars"], "7,260,000"],
    ["m-poll", "data-votes", ["opts"], "Wine tasting in Moravia"],
  ] as const)("%s", async (name, data, ids, shown) => {
    vi.useFakeTimers()
    const html: string = art(name).files.find((file: { path: string }) => file.path === "index.html").content
    // Parsed apart from the page, so the App's own script is read but not run yet.
    const app = new DOMParser().parseFromString(html, "text/html")
    const scripts = [...app.querySelectorAll("script")]
    expect(scripts).toHaveLength(1)
    const script = scripts[0].textContent!
    scripts[0].remove()
    document.body.innerHTML = app.body.innerHTML
    const written = ids.map(text)
    expect(written.join(" ")).toContain(shown)
    expect(document.body.textContent).not.toContain("…")

    const documents = data ? art(data).documents.map((doc: { id: string; value: unknown }) => ({ id: doc.id, version: 1, value: doc.value })) : []
    // A browser makes an element with an id a global of that name; the calculator uses three.
    const globals = ["hv", "cv", "pv", "save", "net", "pay"]
    for (const id of ids) document.getElementById(id)!.innerHTML = ""
    new Function("crewship", ...globals, script)({ data: { get: async () => ({ documents }) } }, ...globals.map(id => document.getElementById(id)))
    await vi.advanceTimersByTimeAsync(10)
    expect(ids.map(text)).toEqual(written)
  })
})
