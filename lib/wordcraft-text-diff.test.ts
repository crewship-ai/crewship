import { describe, expect, it } from "vitest"
import { compareWordText, MAX_ROWS, MAX_TEXT, type WordTextRow } from "./wordcraft-text-diff"

const encode = (value: unknown) => new TextEncoder().encode(typeof value === "string" ? value : JSON.stringify(value))
const para = (text: string, objects?: unknown[]) => ({ kind: "para", text, runs: [], ...(objects ? { objects } : {}) })
const doc = (...text: string[]) => encode({ body: text.map(line => para(line)) })
const compare = (saved: Uint8Array, copy: Uint8Array) => compareWordText(saved, copy)!
const same = (count: number): WordTextRow => ({ in: "same", count }), saved = (text: string): WordTextRow => ({ in: "saved", text }), copy = (text: string): WordTextRow => ({ in: "copy", text })

describe("what differs between two Word documents", () => {
  it.each<[string, string[], string[], WordTextRow[]]>([
    ["changed", ["a", "b", "c"], ["a", "B", "c"], [same(1), saved("b"), copy("B"), same(1)]],
    ["added", ["a"], ["a", "b"], [same(1), copy("b")]],
    ["removed", ["a", "b"], ["b"], [saved("a"), same(1)]],
    ["one of two that are alike removed", ["x", "a", "x"], ["x", "a"], [same(2), saved("x")]],
    ["moved", ["a", "b", "c"], ["b", "c", "a"], [saved("a"), same(2), copy("a")]],
    ["an empty one added", ["a", "b"], ["a", "", "b"], [same(1), copy(""), same(1)]],
    ["all of it removed", ["a"], [], [saved("a")]],
  ])("a paragraph %s", (_, before, after, rows) => expect(compare(doc(...before), doc(...after))).toEqual({ rows, same: false, partial: false, cut: false }))

  it("the same text says so, also when something else differs", () => {
    const bold = encode({ body: [{ ...para("a"), runs: [{ len: 1, props: { bold: true } }] }] })
    expect(compare(doc("a"), bold)).toEqual({ rows: [same(1)], same: true, partial: false, cut: false })
    expect(compare(doc(), doc())).toMatchObject({ same: true, partial: false })
  })

  it("reads tables cell by cell, tables inside them, fields, and notes and headers in order", () => {
    const table = (cells: unknown[]) => ({ kind: "table", grid: [], rows: [{ cells: cells.map(blocks => ({ blocks })) }] })
    const whole = (cell: string, page: string, note: string) => encode({ body: [table([[para("A1")], [table([[para(cell)]])]]), para("Page \uFFFC", [{ type: "field", instr: "PAGE", result: page }])], parts: { 10: { kind: "footnote", blocks: [para("ten")] }, 2: { kind: "footnote", blocks: [para(note)] } } })
    expect(compare(whole("old", "1", "note"), whole("new", "2", "NOTE"))).toEqual({ rows: [same(1), saved("old"), saved("Page 1"), saved("note"), copy("new"), copy("Page 2"), copy("NOTE"), same(1)], same: false, partial: false, cut: false })
  })

  it.each<[string, unknown]>([
    ["a picture", { body: [para("a\uFFFC", [{ type: "image", media: "m" }])] }],
    ["an object that is missing", { body: [para("a\uFFFC")] }],
    ["a kind it does not know", { body: [para("a"), { kind: "canvas" }] }],
    ["a row without cells", { body: [para("a"), { kind: "table", rows: [{}] }] }],
    ["notes it can't read", { body: [para("a")], parts: { 1: { blocks: "?" } } }],
  ])("never calls it all the same with %s", (_, value) => expect(compare(doc("a"), encode(value))).toMatchObject({ same: true, partial: true }))

  it.each([["not JSON", "{"], ["no body", {}], ["a list", []], ["nothing", ""]])("can't compare %s", (_, value) => {
    expect(compareWordText(doc("a"), encode(value))).toBeNull(); expect(compareWordText(encode(value), doc("a"))).toBeNull()
  })
  it("can't compare text that is not valid", () => {
    const broken = doc("a?"); broken[broken.indexOf("?".charCodeAt(0))] = 0xff
    expect(compareWordText(doc("a"), broken)).toBeNull()
  })

  it("lists only so much and says that there is more", () => {
    const many = Array.from({ length: MAX_ROWS + 5 }, (_, i) => `n${i}`), diff = compare(doc(), doc(...many))
    expect(diff.rows).toHaveLength(MAX_ROWS); expect(diff.cut).toBe(true); expect(compare(doc(), doc(...many.slice(0, MAX_ROWS))).cut).toBe(false)
    const long = compare(doc(""), doc("📊".repeat(MAX_TEXT + 1)))
    expect(long.cut).toBe(true); expect(long.rows.at(-1)).toEqual(copy(`${"📊".repeat(MAX_TEXT)}…`))
  })
  it("gives up on two large documents that have nothing in common, not on a large one with one change", () => {
    const lines = (by: string) => Array.from({ length: 3_000 }, (_, i) => `${by}${i}`)
    expect(compareWordText(doc(...lines("a")), doc(...lines("b")))).toBeNull()
    expect(compare(doc(...lines("a")), doc(...lines("a").with(1_500, "x"))).rows).toEqual([same(1_500), saved("a1500"), copy("x"), same(1_499)])
  })
})
