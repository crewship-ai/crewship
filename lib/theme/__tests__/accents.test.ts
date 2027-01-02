import { describe, it, expect, beforeEach, afterEach, vi } from "vitest"
import { readFileSync } from "node:fs"
import path from "node:path"

import { DEFAULT_STYLE, STYLE_STORAGE_KEY } from "../appearance-style"
import { ACCENTS, ACCENT_BOOT_SCRIPT, ACCENT_STORAGE_KEY, BRAND_TOKENS, DEFAULT_ACCENT, STYLE_ACCENTS, accentBlock, applyAccent, defaultAccentFor, isAccentChoice, isAccentId, readStoredAccent } from "../accents"

const css = readFileSync(path.resolve(__dirname, "../../../app/styles/accents.css"), "utf8")

// The registry is what the picker offers; accents.css is what the browser
// paints. They must name the same accents, and every accent must define every
// brand token in both modes — a missing one would silently inherit Blue.
describe("accent registry and stylesheet", () => {
  it("lists blue first; the default is the default style's own accent", () => {
    expect(DEFAULT_ACCENT).toBe(DEFAULT_STYLE.accent)
    expect(DEFAULT_ACCENT).toBe("azurite")
    expect(isAccentChoice(DEFAULT_ACCENT)).toBe(true)
    expect(ACCENTS[0].id).toBe("blue")
  })

  it.each(ACCENTS.map((a) => a.id))("%s defines every brand token in light and dark", (id) => {
    for (const mode of ["light", "dark"] as const) {
      const tokens = accentBlock(css, id, mode)
      expect([...tokens.keys()].sort(), `${id} ${mode}`).toEqual([...BRAND_TOKENS].sort())
    }
  })

  it("has no accent block the registry does not list", () => {
    const inCss = new Set([...css.matchAll(/data-accent="([a-z-]+)"/g)].map((m) => m[1]))
    expect([...inCss].sort()).toEqual([...ACCENTS.map((a) => a.id), ...STYLE_ACCENTS.map((a) => a.id)].sort())
  })

  it.each(STYLE_ACCENTS.map((a) => a.id))("style accent %s defines every brand token in light and dark", (id) => {
    for (const mode of ["light", "dark"] as const) {
      expect([...accentBlock(css, id, mode).keys()].sort(), `${id} ${mode}`).toEqual([...BRAND_TOKENS].sort())
    }
  })

  it("style accents are hidden: valid for a style to carry, never offered in the picker", () => {
    const picker = new Set(ACCENTS.map((a) => a.id as string))
    expect(STYLE_ACCENTS.length).toBeGreaterThanOrEqual(40)
    for (const a of STYLE_ACCENTS) {
      expect(picker.has(a.id), a.id).toBe(false)
      expect(isAccentId(a.id), a.id).toBe(false)
      expect(isAccentChoice(a.id), a.id).toBe(true)
      expect(a.swatch, a.id).toMatch(/^#[0-9A-F]{6}$/)
    }
    expect(new Set(STYLE_ACCENTS.map((a) => a.id)).size).toBe(STYLE_ACCENTS.length)
  })

  it("boot script restores a style accent too", () => {
    const store = new Map<string, string>([[ACCENT_STORAGE_KEY, "clay"]])
    vi.stubGlobal("localStorage", { getItem: (k: string) => store.get(k) ?? null })
    new Function(ACCENT_BOOT_SCRIPT)()
    vi.unstubAllGlobals()
    expect(document.documentElement.dataset.accent).toBe("clay")
    document.documentElement.removeAttribute("data-accent")
  })

  it("never uses a status hue as an accent", () => {
    expect(ACCENTS.map((a) => a.id)).not.toEqual(expect.arrayContaining(["green", "red", "amber", "yellow", "orange"]))
  })
})

describe("applying an accent", () => {
  // vitest.setup.ts stubs localStorage with no-op mocks; these tests need a
  // store that actually keeps what is written.
  beforeEach(() => {
    const store = new Map<string, string>()
    vi.stubGlobal("localStorage", {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
      removeItem: (k: string) => void store.delete(k),
      clear: () => store.clear(),
    })
    document.documentElement.removeAttribute("data-accent")
  })
  afterEach(() => vi.unstubAllGlobals())

  it("recognises only registered ids", () => {
    expect(isAccentId("violet")).toBe(true)
    expect(isAccentId("green")).toBe(false)
    expect(isAccentId(null)).toBe(false)
  })

  it("sets the attribute on <html> and remembers the choice", () => {
    applyAccent("teal")
    expect(document.documentElement.dataset.accent).toBe("teal")
    expect(localStorage.getItem(ACCENT_STORAGE_KEY)).toBe("teal")
  })

  it("boot script restores a stored accent before paint and ignores junk", () => {
    localStorage.setItem(ACCENT_STORAGE_KEY, "indigo")
    new Function(ACCENT_BOOT_SCRIPT)()
    expect(document.documentElement.dataset.accent).toBe("indigo")

    document.documentElement.removeAttribute("data-accent")
    localStorage.setItem(ACCENT_STORAGE_KEY, "url(javascript:alert(1))")
    new Function(ACCENT_BOOT_SCRIPT)()
    expect(document.documentElement.dataset.accent).toBe(DEFAULT_ACCENT)
  })

  it("boot script paints the default style's accent when nothing is stored, and keeps a stored Blue", () => {
    new Function(ACCENT_BOOT_SCRIPT)()
    expect(document.documentElement.dataset.accent).toBe("azurite")
    localStorage.setItem(ACCENT_STORAGE_KEY, "blue")
    new Function(ACCENT_BOOT_SCRIPT)()
    expect(document.documentElement.dataset.accent).toBe("blue")
  })

  it("with no accent stored, the default follows the chosen style: Harbor keeps Blue, Quartz gets Azurite", () => {
    expect(defaultAccentFor(undefined)).toBe("azurite")
    expect(defaultAccentFor("quartz")).toBe("azurite")
    expect(defaultAccentFor("from-the-future")).toBe("azurite")
    expect(defaultAccentFor("harbor")).toBe("blue")
    expect(defaultAccentFor("plum")).toBe("blue")
    const paint = (style: string | null) => {
      if (style === null) localStorage.removeItem(STYLE_STORAGE_KEY)
      else localStorage.setItem(STYLE_STORAGE_KEY, style)
      document.documentElement.removeAttribute("data-accent")
      new Function(ACCENT_BOOT_SCRIPT)()
      return [document.documentElement.dataset.accent, readStoredAccent()]
    }
    expect(paint(JSON.stringify({ v: 1, style: "harbor", knobs: {} }))).toEqual(["blue", "blue"])
    expect(paint(JSON.stringify({ v: 1, style: "quartz", knobs: {} }))).toEqual(["azurite", "azurite"])
    expect(paint(JSON.stringify({ v: 1, style: "from-the-future", knobs: {} }))).toEqual(["azurite", "azurite"])
    expect(paint("{not json")).toEqual(["azurite", "azurite"])
    expect(paint(null)).toEqual(["azurite", "azurite"])
    localStorage.setItem(ACCENT_STORAGE_KEY, "teal")
    expect(paint(JSON.stringify({ v: 1, style: "harbor", knobs: {} }))).toEqual(["teal", "teal"])
  })

  it("boot script cannot close its own <script> tag", () => {
    expect(ACCENT_BOOT_SCRIPT).not.toMatch(/<\/|<!--|\u2028|\u2029/)
  })
})
