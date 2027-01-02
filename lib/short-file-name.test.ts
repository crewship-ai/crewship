import { describe, expect, it } from "vitest"
import { shortFileName } from "./short-file-name"

describe("a file's name inside a sentence", () => {
  it.each([["Budget.xlsx", "Budget.xlsx"], ["  Q3\n plan.xlsx ", "Q3 plan.xlsx"], ["a\u202Exslx.exe", "a xslx.exe"], ["Plan", "Plan"]])("%j reads %j", (name, says) => expect(shortFileName(name)).toBe(says))
  it.each([undefined, null, "", " \n "])("%j is no name", name => expect(shortFileName(name)).toBeUndefined())
  it("keeps the extension of a long name, and never cuts a character in two", () => {
    expect(shortFileName(`${"a".repeat(60)}.xlsx`)).toBe(`${"a".repeat(34)}….xlsx`)
    expect(shortFileName("📊".repeat(60))).toBe(`${"📊".repeat(39)}…`)
    expect(Array.from(shortFileName(`${"č".repeat(60)}.xlsx`)!)).toHaveLength(40)
  })
})
