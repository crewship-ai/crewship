import { describe, expect, it } from "vitest"
import { pageSlug } from "../page-slug"

describe("pageSlug", () => {
  it.each([
    ["Ukázka zahrada", "ukazka-zahrada"],
    ["Uka\u0301zka zahrada", "ukazka-zahrada"],
    ["PŘÍLIŠ ŽLUŤOUČKÝ KŮŇ", "prilis-zlutoucky-kun"],
    ["Łódź, Straße, Tromsø", "lodz-strasse-tromso"],
    ["GROẞE ÆON Đà Nẵng", "grosse-aeon-da-nang"],
    ["İstanbul ışık", "istanbul-isik"],
    ["Crewship™ 2", "crewshiptm-2"],
    ["  Overdue -- invoices! ", "overdue-invoices"],
  ])("%s", (name, slug) => expect(pageSlug(name, "page")).toBe(slug))

  it.each(["", "   ", "!!!", "\u0301", "Привет", "庭"])("falls back when nothing is left of %j", name => expect(pageSlug(name, "garden")).toBe("garden"))

  it("ends with a letter or a digit where the limit cuts it", () => {
    expect(pageSlug("abc def", "page", 4)).toBe("abc")
    expect(pageSlug("ß".repeat(40), "page")).toBe("s".repeat(60))
  })
})
