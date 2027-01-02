import { describe, expect, it } from "vitest"
import { craftAgentChangeNote } from "@/lib/craft-agent-change"
import type { CraftAgentChange, CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"

const event = (app: string, tool: string, change: CraftAgentChange, more: Partial<CraftAgentVersionEvent> = {}): CraftAgentVersionEvent =>
  ({ type: "craft.agent_version", app, pageId: "p", version: "2", baseVersion: "1", mode: "replay", tool, changes: [change], agentId: "a", runId: "r", ...more })
const doc = (version: string, ...body: unknown[]) => ({ version, bytes: new TextEncoder().encode(JSON.stringify({ body: body.map(b => typeof b === "string" ? { kind: "para", text: b } : b) })) })
const sheet = (tool: string, change: CraftAgentChange, more?: Partial<CraftAgentVersionEvent>, earlier?: number) => craftAgentChangeNote(event("gridcraft", tool, change, more), { version: "2" }, undefined, earlier)?.text
const word = (tool: string, change: CraftAgentChange, shown: ReturnType<typeof doc>, before?: ReturnType<typeof doc>, earlier?: number) => craftAgentChangeNote(event("wordcraft", tool, change), shown, before, earlier)?.text

describe("a changed Sheet", () => {
  it.each([
    ["write_range", { kind: "cells", target: "'Budget'!B2:B9", count: 8 }, "The agent wrote cells in Budget!B2:B9."],
    ["write_range", { kind: "cells", target: "'It''s, big'!A1,C3", count: 2 }, "The agent wrote cells in It's, big!A1, C3."],
    ["write_range", { kind: "cells", target: "A1,B2,C3,D4", count: 40 }, "The agent wrote cells in A1, B2 and more (40 cells in all)"],
    ["execute_command", { kind: "cells", target: "A1", count: 1 }, "The agent changed cells in A1."],
    ["insert_chart", { kind: "add_charts", target: "'Sales'!A1:D5", count: 1 }, "The agent added a chart on Sales."],
    ["set_column_width", { kind: "lines", target: "'Sales'!C:D", count: 1 }, "The agent changed a column width in Sales!C:D."],
  ])("%s %o", (tool, change, text) => expect(sheet(tool, change)).toBe(text))
  it.each([["cells", ""], ["cells", "'Open!A1"], ["cells", "everywhere"], ["add_charts", "A1:D5"], ["cells", "'a\u0007'!A1"]])("no place is claimed for %s %s", (kind, target) =>
    expect(sheet("write_range", { kind, target })).toBeUndefined())
  it("says nothing when another version is on the screen", () =>
    expect(craftAgentChangeNote(event("gridcraft", "write_range", { kind: "cells", target: "'Budget'!B2" }), { version: "3" })).toBeUndefined())
  it("an undo names no place, and earlier versions shown with this one are counted", () => {
    expect(sheet("undo", { kind: "undo", target: "v2" }, { undo: { undoesVersion: 2, restoresVersion: 1 } })).toBeUndefined()
    expect(sheet("set_cell", { kind: "cells", target: "A1" }, {}, 2)).toBe("The agent wrote a cell in A1. 2 earlier changes are shown too.")
  })
})

describe("a changed Word document", () => {
  it("quotes the paragraph from the shown version", () => {
    expect(word("insert_paragraph", { kind: "paragraph_inserted", target: "p:1" }, doc("2", "A", "New\ufffc  words"))).toBe("The agent added a paragraph: “New words”")
    expect(word("insert_blocks", { kind: "blocks_inserted", target: "p:0" }, doc("2", "x".repeat(80)))).toBe(`The agent wrote a section that starts with “${"x".repeat(60)}…”`)
    expect(word("format_text", { kind: "text_format", target: "p:0" }, doc("2", "Total"), undefined, 1)).toBe("The agent formatted text in “Total”. 1 earlier change is shown too.")
  })
  it("a replacement is quoted only where the body differs from the version before", () => {
    const change = { kind: "text", target: "document" }
    expect(word("replace_text", change, doc("2", "A", "B2"), doc("1", "A", "B"))).toBe("The agent replaced text, for example in “B2”")
    expect(word("replace_text", change, doc("2", "A"), doc("1", "A"))).toBeUndefined()
    expect(word("replace_text", change, doc("2", "A"))).toBeUndefined()
  })
  it("says nothing when the place is not certain", () => {
    const change = { kind: "paragraph", target: "p:0" }
    // Another version is on the screen: its paragraphs may be numbered differently.
    expect(word("rewrite_paragraph", change, doc("3", "A"))).toBeUndefined()
    // The named paragraph is as it was.
    expect(word("rewrite_paragraph", change, doc("2", "A"), doc("1", "A"))).toBeUndefined()
    expect(word("rewrite_paragraph", { ...change, target: "p:9" }, doc("2", "A"))).toBeUndefined()
    expect(word("insert_table", { kind: "table", target: "p:0" }, doc("2", { kind: "table" }))).toBeUndefined()
    expect(craftAgentChangeNote(event("wordcraft", "rewrite_paragraph", change), { version: "2", bytes: new TextEncoder().encode("PK") })).toBeUndefined()
  })
})
