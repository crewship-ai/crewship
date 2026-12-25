import { describe, expect, it } from "vitest"
import { contrastRatio } from "@/components/features/artifacts/design-system/contrast"
import type { DashboardCollection } from "@/lib/pages/artifact-dashboard"
import { readableAccent, themeAttributes } from "../theme"
import { axisNames, axisValues } from "../chart-scale"
import { rowsOf, valueOf, WRITERS } from "../values"

const { short, value: write } = WRITERS.en

const rows = (values: Record<string, unknown>): DashboardCollection => ({ collection: "c", code_version: 1,
  documents: Object.entries(values).map(([id, v]) => ({ id, version: 1, value: { v }, updated_at: "2026-01-01T00:00:00Z", source_label: "", source_kind: "agent" })) })
const order = (values: Record<string, unknown>, sort: string) => rowsOf(rows(values), { collection: "c", sort }, 200).rows.map(row => row.id)

describe("rows", () => {
  it("sorts numbers as numbers, keeps ties by key and puts a missing value last both ways", () => {
    const values = { d: 10, b: 9, c: 10, a: null, e: 100 }
    expect(order(values, "v")).toEqual(["b", "c", "d", "e", "a"])
    expect(order(values, "-v")).toEqual(["e", "c", "d", "b", "a"])
  })
  it("counts everything the reader has and never shows more than the limit", () => {
    expect(rowsOf(rows({ a: 1, b: 2, c: 3 }), { collection: "c", limit: 2 }, 50)).toMatchObject({ total: 3, rows: [{ id: "a" }, { id: "b" }] })
    expect(rowsOf(undefined, { collection: "c" }, 50)).toEqual({ rows: [], total: 0 })
  })
  it("reads only the document's own plain values", () => {
    const [row] = rows({ a: { nested: 1 } }).documents
    expect(valueOf(row, "v")).toBeNull()
    expect(valueOf(row, "constructor")).toBeNull()
    expect(valueOf(row, "__proto__")).toBeNull()
  })
})

describe("values", () => {
  it("reads percent as a share and a date as a day", () => {
    expect(write(0.15, "percent")).toBe("15%")
    expect(write("2026-03-01", "date")).toBe("Mar 1, 2026")
  })
  it("keeps small shares apart beside chart points", () => {
    expect(new Set([0.15, 0.2, 0.04, 0].map(short)).size).toBe(4)
  })
  it("writes in the language of the App, not of the reader", () => {
    const { cs } = WRITERS
    expect(cs.number(1250.5)).toMatch(/^1\s250,5$/)
    expect(cs.value("2026-03-01", "date")).toMatch(/^1\.\s?3\.\s?2026$/)
    expect([true, false].map(value => cs.value(value))).toEqual(["Ano", "Ne"])
    expect(["č", "c", "d"].sort(cs.compare)).toEqual(["c", "č", "d"])
  })
  it("shows what it cannot read as it was written", () => {
    for (const [value, format] of [["2026-02-30", "date"], ["1. 3. 2026", "date"], ["2026-03-01T09:00", "datetime"], ["soon", "datetime"], ["12 000", "number"]] as const) expect(write(value, format)).toBe(value)
  })
})

it("corrects any accent until it can be read, and leaves a readable one alone", () => {
  for (const accent of ["#FFEE00", "#ffffff", "#000000", "#11645C", "#7A3E9D", "#808080"]) {
    expect(contrastRatio(readableAccent(accent, "light"), "#ECECE8")).toBeGreaterThanOrEqual(4.5)
    expect(contrastRatio(readableAccent(accent, "dark"), "#26282F")).toBeGreaterThanOrEqual(4.5)
  }
  expect(readableAccent("#11645C", "light")).toBe("#11645c")
})

describe("the axes of a chart", () => {
  it("has a few round values that include zero and every measured one", () => {
    expect(axisValues([182, 334])).toEqual([0, 100, 200, 300, 400])
    expect(axisValues([-0.1, 0.2])).toEqual([-0.1, 0, 0.1, 0.2])
    for (const values of [[], [0, 0]]) expect(axisValues(values)).toEqual([0, 1])
    for (const values of [[4.1, 2.6], [1120, 225], [-5, -3], [1e-7], [9.99e12, 1]]) {
      const axis = axisValues(values)
      expect(axis).toContain(0)
      expect(axis.length).toBeLessThanOrEqual(7)
      expect(Math.min(...axis)).toBeLessThanOrEqual(Math.min(...values))
      expect(Math.max(...axis)).toBeGreaterThanOrEqual(Math.max(...values))
    }
  })
  it("leaves names out rather than letting them touch, and keeps the last one", () => {
    const letters = (text: string) => text.length * 6, months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun"]
    expect(axisNames(months, 40, true, letters)).toEqual(months)
    expect(axisNames(months, 20, true, letters)).toEqual([null, "Feb", null, "Apr", null, "Jun"])
    expect(axisNames(["Warehouse", "Office", null], 45, false, letters)).toEqual(["Wareh…", "Office", null])
  })
})

it("gives an App without an accent the colour of its style", () => {
  for (const [style, accent] of [["clean", "#0E6BE8"], ["editorial", "#7A4B2A"], ["vivid", "#6D28D9"], ["crewship", "#1B75FE"]] as const) {
    expect(themeAttributes({ style }).style["--app-accent-light"]).toBe(readableAccent(accent, "light"))
  }
})
