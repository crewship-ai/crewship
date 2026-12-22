import { describe, expect, it } from "vitest"
import { effectivePins, lastKind, matchesKind, movePin, PIN_MAX, pushRecent, togglePin } from "../new-artifact-prefs"

describe("New artifact pins", () => {
  it("defaults to the first five kinds this person can make, in the library order", () => {
    expect(effectivePins(null, ["docs", "slides", "design", "app", "word", "sheet", "pdf", "cad"])).toEqual(["app", "word", "sheet", "pdf", "cad"])
    expect(effectivePins(null, ["app", "word"])).toEqual(["app", "word"])
  })

  it("keeps a stored list as it is, dropping only names that are not kinds", () => {
    expect(effectivePins(["sheet", "word"], ["word", "sheet", "app"])).toEqual(["sheet", "word"])
    expect(effectivePins(["sheet", "nope", "sheet"] as never, ["sheet"])).toEqual(["sheet"])
    // A kind parked since it was pinned leaves the list.
    expect(effectivePins(["slides", "word"], ["word"])).toEqual(["word"])
    expect(effectivePins([], ["word"])).toEqual([])
    // Dashboard became part of App: its pin stays, once.
    expect(effectivePins(["dashboard", "word", "app"], ["app", "word"])).toEqual(["app", "word"])
    expect(lastKind(["dashboard"], ["word", "app"])).toBe("app")
  })

  it("pins up to five, refuses a sixth and anything this person cannot make", () => {
    expect(togglePin(["word"], "sheet", ["word", "sheet"])).toEqual({ pins: ["word", "sheet"], result: "pinned" })
    expect(togglePin(["word", "sheet"], "word", ["word", "sheet"])).toEqual({ pins: ["sheet"], result: "unpinned" })
    const full = ["docs", "pdf", "slides", "design", "app"] as const
    expect(full).toHaveLength(PIN_MAX)
    expect(togglePin(full, "word", ["docs", "pdf", "slides", "design", "app", "word"])).toEqual({ pins: full, result: "full" })
    expect(togglePin(["word"], "sheet", ["word"])).toEqual({ pins: ["word"], result: "unavailable" })
    // Unpinning always works, even a kind that is no longer available here.
    expect(togglePin(["word", "sheet"], "sheet", ["word"])).toEqual({ pins: ["word"], result: "unpinned" })
  })

  it("moves a pin up or down and leaves the ends alone", () => {
    expect(movePin(["word", "sheet", "app"], "sheet", -1)).toEqual(["sheet", "word", "app"])
    expect(movePin(["word", "sheet", "app"], "sheet", 1)).toEqual(["word", "app", "sheet"])
    expect(movePin(["word", "sheet"], "word", -1)).toEqual(["word", "sheet"])
    expect(movePin(["word", "sheet"], "sheet", 1)).toEqual(["word", "sheet"])
  })
})

describe("New artifact recent and last", () => {
  it("puts the newest first, once, and keeps four", () => {
    expect(pushRecent(["word", "app", "sheet", "pdf"], "sheet")).toEqual(["sheet", "word", "app", "pdf"])
    expect(pushRecent(["word", "app", "sheet", "pdf"], "cad")).toEqual(["cad", "word", "app", "sheet"])
    expect(pushRecent(null, "app")).toEqual(["app"])
  })

  it("the main button makes the last kind still available, else the first available", () => {
    expect(lastKind(["sheet", "word"], ["word", "sheet"])).toBe("sheet")
    expect(lastKind(["sheet", "word"], ["word"])).toBe("word")
    expect(lastKind([], ["app", "word"])).toBe("app")
    expect(lastKind(["sheet"], [])).toBeUndefined()
  })
})

describe("New artifact search", () => {
  it("finds a kind by name, editor, file type or description", () => {
    expect(matchesKind("sheet", "sheet")).toBe(true)
    expect(matchesKind("sheet", "grid")).toBe(true)
    expect(matchesKind("sheet", ".xlsx")).toBe(true)
    expect(matchesKind("word", "docx")).toBe(true)
    expect(matchesKind("app", "dashboard")).toBe(true)
    expect(matchesKind("word", "grid")).toBe(false)
    expect(matchesKind("app", "")).toBe(true)
  })
})
