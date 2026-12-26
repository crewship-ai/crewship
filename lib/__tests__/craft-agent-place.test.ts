import { readFileSync } from "node:fs"
import { describe, expect, it } from "vitest"
import { craftActivityRunning, craftActivitySaved } from "../craft-agent-activity"
import { craftCallPlace, craftPlaceParams } from "../craft-agent-place"
import type { CraftAgentChange } from "@/lib/mooring/craft-agent-tools"

// As a call reaches the label: its parameters reduced to what says a place.
const running = (app: string, tool: string, params: Record<string, unknown>) => craftActivityRunning(app, tool, craftPlaceParams(params), "Alex")
const saved = (app: string, tool: string, ...changes: CraftAgentChange[]) => craftActivitySaved({ app, tool, changes })?.replace(" Opening the new version…", "")

describe("a running call names what it changes", () => {
  it.each([
    ["gridcraft", "write_range", { range: "Sales!B2:D9", values: [["secret"]] }, "writing cells Sales!B2:D9"],
    ["gridcraft", "write_range", { range: "$b$2:$d$9", sheet: "Sales" }, "writing cells Sales!B2:D9"],
    ["gridcraft", "clear_range", { range: "'It''s, big'!A1" }, "clearing cell It's, big!A1"],
    ["gridcraft", "set_cell", { cell: "A1", input: "secret" }, "writing cell A1"],
    ["gridcraft", "replace_in_range", { range: "L!B8:B577", find: "secret", replace: "secret" }, "replacing values in L!B8:B577"],
    ["gridcraft", "insert_chart", { range: "A1:B6", at: "'Souhrn'!F2", title: "secret" }, "adding a chart on Souhrn"],
    ["gridcraft", "insert_chart", { range: "Sales!A1:D5", type: "column" }, "adding a chart from Sales!A1:D5"],
    ["gridcraft", "set_column_width", { cols: "Sales!B:D", width: 90 }, "changing the width of columns B:D on Sales"],
    ["gridcraft", "set_row_height", { rows: "1:1" }, "changing the height of row 1"],
    ["gridcraft", "insert_sheet", { name: "Costs" }, "adding the sheet Costs"],
    ["gridcraft", "edit_workbook", { sheets: [{ sheet: "Sales", cells: ["secret"] }, { name: "Costs" }] }, "changing the sheets Sales and Costs"],
    ["pdfcraft", "text_edit", { page: 1, paragraph: 2, text: "secret" }, "changing paragraph 2 on page 1"],
    ["pdfcraft", "comment_delete", { page: 4, index: 3 }, "deleting a comment on page 4"],
    ["pdfcraft", "page_rotate", { pages: [2, 3, 5], degrees: 90 }, "rotating pages 2, 3 and 5"],
    ["pdfcraft", "page_delete", { pages: [1, 2, 3, 4] }, "deleting 4 pages"],
    ["cadcraft", "laymch", { handles: ["117", "118"], layer: "A-DOOR-NEW" }, "moving 2 objects to layer A-DOOR-NEW"],
    ["cadcraft", "layer.set", { name: "QA_LAYER", color: 5 }, "changing layer QA_LAYER"],
    ["cadcraft", "rename", { table: "layer", from: "A-FURN", to: "A-FURN-X" }, "renaming layer A-FURN"],
    ["cadcraft", "erase", { handles: ["117"] }, "erasing 1 object"],
    ["figcraft", "node.create", { type: "frame", name: "Hero" }, "adding a frame “Hero”"],
    ["figcraft", "node.create", { type: "text", name: "secret", text: "secret" }, "adding a text layer"],
    ["figcraft", "node.set", { ids: [10, 11] }, "changing 2 layers"],
    ["figcraft", "command.batch", { commands: [{ command: "text.set", params: { id: 8, text: "secret" } }, { command: "node.set", params: { ids: [8, 9] } }] }, "making 2 changes to 2 layers"],
    ["deckcraft", "slide.move", { slide: 4, to: 2 }, "moving slide 4 to place 2"],
    ["deckcraft", "slide.hide", { slide: 3, hidden: true }, "changing whether slide 3 is hidden"],
    ["deckcraft", "command.batch", { commands: [{ command: "text.set", params: { slide: 2, text: "secret" } }, { command: "slide.notes", params: { slide: 5 } }] }, "making 2 changes on slides 2 and 5"],
    // A deleted slide renumbers the others.
    ["deckcraft", "command.batch", { commands: [{ command: "slide.delete", params: { slide: 2 } }, { command: "text.set", params: { slide: 2 } }] }, "making 2 changes"],
  ])("%s %s %o", (app, tool, params, text) => expect(running(app, tool, params)).toBe(`Alex is ${text}…`))

  it.each([
    ["gridcraft", "write_range", { range: "everywhere" }, "writing cells"],
    ["gridcraft", "write_range", { range: "'\u202e'!A1" }, "writing cells"],
    ["gridcraft", "set_column_width", { cols: "1:2" }, "changing a column width"],
    ["pdfcraft", "page_rotate", { pages: ["2"] }, "rotating pages"],
    ["pdfcraft", "text_edit", { page: 0, text: "secret" }, "changing text"],
    // The page is where the bookmark leads, not where it is.
    ["pdfcraft", "bookmark_set_page", { path: [1], page: 2 }, "changing a bookmark"],
    ["cadcraft", "laymch", { layer: "\n" }, "moving objects to another layer"],
    ["cadcraft", "textedit", { handle: "12F", text: "secret" }, "changing text"],
    ["figcraft", "node.set", { ids: [10], name: "secret" }, "changing a layer"],
  ])("falls back to general words: %s %s %o", (app, tool, params, text) => expect(running(app, tool, params)).toBe(`Alex is ${text}…`))

  it.each([
    ["gridcraft", "write_range", { range: "'a\u202eb'!A1" }, "writing cell ab!A1"],
    ["gridcraft", "write_range", { range: "A1", sheet: "Q1\r\nplan\u0000" }, "writing cell Q1 plan!A1"],
    ["gridcraft", "insert_sheet", { name: " Costs\u2028\t2026\u200b " }, "adding the sheet Costs 2026"],
    ["gridcraft", "insert_sheet", { name: "x".repeat(150) }, `adding the sheet ${"x".repeat(60)}…`],
    ["gridcraft", "edit_workbook", { sheets: [{ name: "a\nb" }] }, "changing the sheet a b"],
    ["cadcraft", "laymch", { layer: "a\nb" }, "moving objects to layer a b"],
  ])("keeps a name on one line, bounded and without control characters: %s %s %o", (app, tool, params, text) => expect(running(app, tool, params)).toBe(`Alex is ${text}…`))

  it("does the same to the agent's own name", () => {
    expect(craftActivityRunning("cadcraft", "erase", {}, "Al\u202e\nex")).toBe("Al ex is erasing objects…")
    expect(craftActivityRunning("cadcraft", "erase", {}, "y".repeat(500))).toBe(`${"y".repeat(60)}… is erasing objects…`)
  })

  it("keeps no text, value or file of a call", () => {
    expect(JSON.stringify(craftPlaceParams({ range: "A1", values: [["secret"]], text: "secret", contents: "secret", replace: "secret", source: "secret", sheets: [{ sheet: "S", cells: "secret" }], commands: [{ command: "text.set", params: { slide: 1, text: "secret" } }] }))).not.toContain("secret")
    expect(craftPlaceParams(null)).toEqual({})
  })
})

describe("a call of any shape", () => {
  it.each([
    ["deckcraft", [{ command: { toString: 0 } }], "a change"],
    ["deckcraft", [{ command: ["text.set"], params: { slide: 2 } }], "a change"],
    ["deckcraft", [{ command: "text.set", params: { slide: 2 } }, null], "several changes"],
    ["deckcraft", [{ command: "text.set", params: [2] }, { command: "text.set", params: { slide: 2 } }], "several changes"],
    ["figcraft", [{ command: { toString: 0 } }, { command: "node.set", params: { ids: [1] } }], "several changes"],
    ["figcraft", Array.from({ length: 201 }, () => ({ command: "node.set", params: { id: 1 } })), "several changes"],
    // The steps are sound; only which layers they change is not known.
    ["figcraft", [{ command: "node.set", params: { ids: [{}] } }, { command: "node.set", params: { id: 1 } }], "2 changes"],
  ])("says only general words when a step of a batch is broken: %s %o", (app, commands, what) => {
    expect(running(app, "command.batch", { commands })).toBe(`Alex is making ${what}…`)
    expect(craftCallPlace(app, "command.batch", { commands }, "several changes")).toBe(what)
  })

  it("counts no layers, objects or pages when one of them is not one", () => {
    expect(running("figcraft", "node.set", { ids: [1, 2, {}] })).toBe("Alex is changing a layer…")
    expect(running("cadcraft", "erase", { handles: ["1", ["2"]] })).toBe("Alex is erasing objects…")
    expect(running("pdfcraft", "page_delete", { pages: [1, { toString: 0 }] })).toBe("Alex is deleting pages…")
    expect(running("figcraft", "node.set", { ids: [7, 7, 8] })).toBe("Alex is changing 2 layers…")
  })

  // Every tool of the policy, with parameters nobody promised: from a fixed seed, so a failure repeats.
  it.each(["wordcraft", "gridcraft", "cadcraft", "pdfcraft", "figcraft", "deckcraft"])("never throws and says one plain line: %s", app => {
    let seed = 20261226
    const random = (n: number) => { seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0; return Math.floor(seed / 2 ** 32 * n) }
    const keys = ["page", "pages", "slide", "to", "at", "paragraph", "line", "after", "range", "cell", "sheet", "sheets", "cols", "rows", "layer", "name", "table", "from", "type", "id", "ids", "handles", "commands", "command", "params", "toString", "valueOf", "length", "__proto__", "constructor"]
    const strings = ["", " ", "A1", "Sales!B2:D9", "'It''s'!A1", "'!A1", "!", "B:D", "1:2", "text.set", "slide.notes", "node.set", "layer", "frame", "toString", "__proto__", "a\nb\u202ec\u0000", "x".repeat(150), "\ud800", "x".repeat(5000)]
    const numbers = [0, 1, 2, -1, 1.5, NaN, Infinity, -0, 2 ** 53, 1e308]
    const any = (depth: number): unknown => {
      const kind = random(depth > 0 ? 9 : 6)
      if (kind < 2) return strings[random(strings.length)]
      if (kind < 4) return numbers[random(numbers.length)]
      if (kind === 4) return [null, undefined, true, false][random(4)]
      if (kind === 5) return { toString: 0, valueOf: 0 }
      if (kind === 6) return Array.from({ length: random(5) }, () => any(depth - 1))
      const out = kind === 7 ? Object.create(null) as Record<string, unknown> : {}
      for (let i = random(6); i > 0; i--) Object.defineProperty(out, keys[random(keys.length)], { value: any(depth - 1), enumerable: true, configurable: true, writable: true })
      return out
    }
    const shaped = () => { const out: Record<string, unknown> = {}; for (const key of keys.slice(0, 23)) if (random(3) === 0) out[key] = any(3); return out }
    const tools = (JSON.parse(readFileSync(`internal/craftagent/policy/${app}.json`, "utf8")) as { tools: { name: string }[] }).tools.map(tool => tool.name)
    for (const tool of [...tools, "toString", ""]) for (let i = 0; i < 300; i++) {
      const params = i % 4 === 0 ? any(3) : shaped()
      const kept = craftPlaceParams(params)
      for (const said of [craftCallPlace(app, tool, params, "WHAT"), craftCallPlace(app, tool, kept, "WHAT"), craftActivityRunning(app, tool, kept, "Alex")]) {
        if (said === undefined) continue
        expect(said).not.toMatch(/undefined|null|NaN|Infinity|\[object|function|[\p{Cc}\p{Zl}\p{Zp}\p{Cs}\u202a-\u202e]/u)
        expect(said.length).toBeLessThan(400)
      }
    }
  })
})

describe("a saved version names what the server says it changed", () => {
  it.each([
    ["gridcraft", "write_range", [{ kind: "cells", target: "'Budget'!B2:B9", count: 8 }], "wrote cells in Budget!B2:B9."],
    ["gridcraft", "edit_workbook", [{ kind: "addresses", target: "kept" }, { kind: "sheet_added", target: "New" }, { kind: "range", target: "'New'!A1:B2", count: 4 }, { kind: "range", target: "'New'!D1", count: 1 }, { kind: "range", target: "'New'!F1", count: 1 }], "changed the workbook in New!A1:B2, New!D1 and more (6 cells in all)."],
    ["gridcraft", "execute_command", [{ kind: "cells", target: "A1", count: 1 }], "changed cells in A1."],
    ["gridcraft", "write_range", [{ kind: "cells", target: "'a\u202eb'!B2", count: 1 }], "wrote cells in ab!B2."],
    ["gridcraft", "write_range", [{ kind: "cells", target: `'${"x".repeat(300)}'!B2`, count: 1 }], `wrote cells in ${"x".repeat(60)}…!B2.`],
    ["wordcraft", "insert_paragraph", [{ kind: "paragraph_inserted", target: "p:3", count: 1 }], "added a paragraph (block 4)."],
    ["pdfcraft", "comment_add", [{ kind: "annotation", target: "page:2 note", count: 1 }], "added a comment on page 2."],
    ["pdfcraft", "page_rotate", [{ kind: "page", target: "rotate", count: 1 }], "rotated pages."],
    ["deckcraft", "command.batch", [{ kind: "text.set", target: "slide:2", count: 1 }, { kind: "slide.notes", target: "slide:3", count: 1 }], "made several changes on slides 2 and 3."],
    ["deckcraft", "slide.move", [{ kind: "slide.move", target: "slide:2>4", count: 1 }], "moved a slide."],
    ["cadcraft", "layer.new", [{ kind: "table_record", target: "LAYER/A-DOOR" }], "added layer A-DOOR."],
    ["cadcraft", "move", [{ kind: "entity", target: "117" }, { kind: "entity", target: "118" }], "moved 2 objects."],
    ["cadcraft", "laymch", [{ kind: "entity", target: "117" }], "moved 1 object to another layer."],
    ["cadcraft", "move", [{ kind: "entity", target: "117" }, { kind: "entities", count: 900 }], "moved objects."],
    ["figcraft", "node.set", [{ kind: "node.set", target: "node:10,node:11", count: 2 }], "changed 2 layers."],
    ["figcraft", "node.set", [], "changed a layer."],
  ] as [string, string, CraftAgentChange[], string][])("%s %s %o", (app, tool, changes, text) => expect(saved(app, tool, ...changes)).toBe(`The agent ${text}`))

  it("says nothing when neither the tool nor the server names what changed", () => {
    expect(saved("deckcraft", "command.batch")).toBeUndefined()
    expect(saved("gridcraft", "edit_workbook")).toBeUndefined()
    expect(craftActivityRunning("gridcraft", "edit_workbook", {}, "Alex")).toBeUndefined()
    expect(craftActivityRunning("figcraft", "command.batch", {}, "Alex")).toBeUndefined()
  })
})
