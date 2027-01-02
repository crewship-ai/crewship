import { describe, it, expect } from "vitest"
import { readFileSync } from "node:fs"
import path from "node:path"

import { ACCENTS, DEFAULT_ACCENT, STYLE_ACCENTS, accentBlock, type AccentId, type StyleAccentId } from "@/lib/theme/accents"

// Guards the WCAG AA (4.5:1) contrast of the dark-theme brand tokens in
// app/globals.css. The app renders dark-only (<html className="dark">),
// so these pairs are exactly what axe's color-contrast rule measures in
// e2e/a11y.spec.ts — this test pins the same math at unit level so a
// token regression fails fast without a Playwright run.
//
// History: --primary-foreground used to be white on #1E7BFE (3.95:1),
// which forced the color-contrast axe rule to stay disabled.

const css = readFileSync(path.resolve(__dirname, "../../app/globals.css"), "utf8")
const accentsCss = readFileSync(path.resolve(__dirname, "../../app/styles/accents.css"), "utf8")

// ── minimal color math (sRGB + OKLCH → relative luminance) ──────────────

function srgbChannelToLinear(c: number): number {
  return c <= 0.04045 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4)
}

function luminanceFromRgb([r, g, b]: [number, number, number]): number {
  return (
    0.2126 * srgbChannelToLinear(r) +
    0.7152 * srgbChannelToLinear(g) +
    0.0722 * srgbChannelToLinear(b)
  )
}

function hexToRgb(hex: string): [number, number, number] {
  const h = hex.replace("#", "")
  return [
    parseInt(h.slice(0, 2), 16) / 255,
    parseInt(h.slice(2, 4), 16) / 255,
    parseInt(h.slice(4, 6), 16) / 255,
  ]
}

// OKLCH → linear sRGB (Björn Ottosson's reference transform).
function oklchToRgb(l: number, c: number, hDeg: number): [number, number, number] {
  const h = (hDeg * Math.PI) / 180
  const a = c * Math.cos(h)
  const b = c * Math.sin(h)
  const l_ = l + 0.3963377774 * a + 0.2158037573 * b
  const m_ = l - 0.1055613458 * a - 0.0638541728 * b
  const s_ = l - 0.0894841775 * a - 1.291485548 * b
  const L = l_ ** 3
  const M = m_ ** 3
  const S = s_ ** 3
  const rLin = 4.0767416621 * L - 3.3077115913 * M + 0.2309699292 * S
  const gLin = -1.2684380046 * L + 2.6097574011 * M - 0.3413193965 * S
  const bLin = -0.0041960863 * L - 0.7034186147 * M + 1.707614701 * S
  const toGamma = (x: number) => {
    const v = Math.min(1, Math.max(0, x))
    return v <= 0.0031308 ? 12.92 * v : 1.055 * Math.pow(v, 1 / 2.4) - 0.055
  }
  return [toGamma(rLin), toGamma(gLin), toGamma(bLin)]
}

function contrast(fgLum: number, bgLum: number): number {
  const [hi, lo] = fgLum > bgLum ? [fgLum, bgLum] : [bgLum, fgLum]
  return (hi + 0.05) / (lo + 0.05)
}

// Alpha-composite fg over bg in gamma sRGB space (how CSS resolves
// translucent backgrounds like bg-primary/15 before axe measures them).
function blend(
  fg: [number, number, number],
  alpha: number,
  bg: [number, number, number],
): [number, number, number] {
  return [
    alpha * fg[0] + (1 - alpha) * bg[0],
    alpha * fg[1] + (1 - alpha) * bg[1],
    alpha * fg[2] + (1 - alpha) * bg[2],
  ]
}

// ── token extraction, per theme block ─────────────────────────────────────
//
// Harbor ships two palettes: :root (light) and .dark (the default). Each is a
// block in globals.css ending where the next one starts; a token missing from
// a block is a test failure, not a silent fallback.
//
// Brand-coloured tokens (--primary, --ring, links, blue chips …) hold
// `var(--brand-*)`; the colour itself lives in app/styles/accents.css, one
// block per accent and mode. Every check below runs for every accent in
// ACCENTS, so a new accent cannot ship below AA.

const THEMES = {
  day: [":root {\n  /* ── Light surfaces", "\n.dark {"],
  night: ["\n.dark {", "@theme inline"],
} as const
type Theme = keyof typeof THEMES

function block(theme: Theme): string {
  const [from, to] = THEMES[theme]
  const start = css.indexOf(from)
  const end = css.indexOf(to, start + 1)
  expect(start, `${theme} block present`).toBeGreaterThan(-1)
  expect(end, `${theme} block terminated`).toBeGreaterThan(start)
  return css.slice(start, end)
}

function token(theme: Theme, name: string, accent: AccentId | StyleAccentId = DEFAULT_ACCENT): string {
  const m = block(theme).match(new RegExp(`--${name}:\\s*([^;]+);`))
  expect(m, `--${name} present in the ${theme} theme`).toBeTruthy()
  const value = (m as RegExpMatchArray)[1].trim()
  const ref = value.match(/^var\(--(brand[a-z-]*)\)$/)
  if (!ref) return value
  const brand = accentBlock(accentsCss, accent, theme === "night" ? "dark" : "light").get(ref[1])
  expect(brand, `--${ref[1]} defined for accent ${accent} (${theme})`).toBeTruthy()
  return brand as string
}

function tokenRgb(theme: Theme, name: string, accent?: AccentId | StyleAccentId): [number, number, number] {
  const value = token(theme, name, accent)
  const hex = value.match(/^#([0-9a-fA-F]{6})$/)
  if (hex) return hexToRgb(value)
  const ok = value.match(/^oklch\(([\d.]+)\s+([\d.]+)\s+([\d.]+)\)$/)
  expect(ok, `--${name} is hex or simple oklch (got: ${value})`).toBeTruthy()
  const [, l, c, h] = ok as RegExpMatchArray
  return oklchToRgb(Number(l), Number(c), Number(h))
}

const WHITE = luminanceFromRgb([1, 1, 1])
// The picker's accents and the hidden ones a style carries: all on Harbor too,
// since the accent outlives a switch of style.
const ACCENT_IDS = [...ACCENTS.map((a) => a.id), ...STYLE_ACCENTS.map((a) => a.id)]

// The dark theme carries the full axe-parity suite (the app is dark by default).
describe.each(ACCENT_IDS)("accent %s — dark theme WCAG AA contrast (axe color-contrast parity)", (accent) => {
  const theme = "night" as const
  const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name, accent))

  it("primary-foreground on primary (bg-primary fills) ≥ 4.5:1", () => {
    expect(contrast(lum("primary-foreground"), lum("primary"))).toBeGreaterThanOrEqual(4.5)
  })

  it("primary as text on background and card ≥ 4.5:1", () => {
    expect(contrast(lum("primary"), lum("background"))).toBeGreaterThanOrEqual(4.5)
    expect(contrast(lum("primary"), lum("card"))).toBeGreaterThanOrEqual(4.5)
  })

  it("primary-hover as chip text on bg-primary/15, /20 over card and /25 over both ≥ 4.5:1", () => {
    const hover = lum("primary-hover")
    const primary = tokenRgb(theme, "primary", accent)
    for (const [alpha, surface] of [[0.15, "card"], [0.2, "card"], [0.25, "card"], [0.25, "background"]] as const) {
      const tinted = luminanceFromRgb(blend(primary, alpha, tokenRgb(theme, surface, accent)))
      expect(contrast(hover, tinted), `text-primary-hover on bg-primary/${alpha * 100} over ${surface}`).toBeGreaterThanOrEqual(4.5)
    }
  })

  it("primary-foreground on primary-hover ≥ 4.5:1", () => {
    expect(contrast(lum("primary-foreground"), lum("primary-hover"))).toBeGreaterThanOrEqual(4.5)
  })
})

// What both Harbor themes must hold, for every accent.
describe.each(ACCENT_IDS.flatMap((accent) => (["day", "night"] as const).map((theme) => [accent, theme] as const)))(
  "accent %s — %s theme Harbor contrast",
  (accent, theme) => {
    const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name, accent))

    it("white on primary-strong and primary-strong-hover (filled button) ≥ 4.5:1", () => {
      expect(contrast(WHITE, lum("primary-strong"))).toBeGreaterThanOrEqual(4.5)
      expect(contrast(WHITE, lum("primary-strong-hover"))).toBeGreaterThanOrEqual(4.5)
    })

    it("links (primary-hover) and primary text on background and card ≥ 4.5:1", () => {
      for (const name of ["primary-hover", "primary"]) {
        expect(contrast(lum(name), lum("background")), `${name} on background`).toBeGreaterThanOrEqual(4.5)
        expect(contrast(lum(name), lum("card")), `${name} on card`).toBeGreaterThanOrEqual(4.5)
      }
    })

    it("blue (brand) chip text on its fill ≥ 4.5:1", () => {
      expect(contrast(lum("chip-info-fg"), lum("chip-info-bg"))).toBeGreaterThanOrEqual(4.5)
    })
  },
)

// Accent-independent tokens.
describe.each(["day", "night"] as const)("%s theme neutral and status contrast", (theme) => {
  const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name))

  it("muted-foreground on background and card ≥ 4.5:1", () => {
    expect(contrast(lum("muted-foreground"), lum("background"))).toBeGreaterThanOrEqual(4.5)
    expect(contrast(lum("muted-foreground"), lum("card"))).toBeGreaterThanOrEqual(4.5)
  })

  // The dim metadata tier. Replaces text-muted-foreground/40–/70, which
  // composited to 1.74–3.21:1 on the dark background.
  it("muted-foreground-soft on card ≥ 4.5:1", () => {
    expect(contrast(lum("muted-foreground-soft"), lum("card"))).toBeGreaterThanOrEqual(4.5)
  })

  it.each(["ok", "warn", "danger", "neutral", "violet"])("chip %s text on its fill ≥ 4.5:1", (tone) => {
    expect(contrast(lum(`chip-${tone}-fg`), lum(`chip-${tone}-bg`))).toBeGreaterThanOrEqual(4.5)
  })
})

// Light is the first light palette the app shows. The semantic tokens double as
// text colours (text-success, text-destructive …) and were tuned for a dark
// ground, where lightness ≥ 0.72 reads; on white those fell to ~2–3:1.
describe("day theme semantic text contrast", () => {
  it.each(["success", "warn", "destructive", "info", "notice", "gold"])("text-%s on card ≥ 4.5:1", (name) => {
    expect(contrast(luminanceFromRgb(tokenRgb("day", name)), luminanceFromRgb(tokenRgb("day", "card")))).toBeGreaterThanOrEqual(4.5)
  })
})

// The rail's concept hues (lib/concept-accents.ts) beyond the semantic set:
// each is a glyph colour, so it has to read as text on the card in both themes.
describe("concept hue text contrast", () => {
  const HUES = ["indigo", "rose", "lime", "orange", "azure"]
  it.each(HUES)("text-%s on card ≥ 4.5:1 in the day theme", (name) => {
    expect(contrast(luminanceFromRgb(tokenRgb("day", name)), luminanceFromRgb(tokenRgb("day", "card")))).toBeGreaterThanOrEqual(4.5)
  })
  it.each(HUES)("text-%s on card ≥ 4.5:1 in the night theme", (name) => {
    expect(contrast(luminanceFromRgb(tokenRgb("night", name)), luminanceFromRgb(tokenRgb("night", "card")))).toBeGreaterThanOrEqual(4.5)
  })
})

// ── Harbor 2 ─────────────────────────────────────────────────────────────
//
// The Harbor 2 revision keeps every token name and moves the values to the
// design's (pinned mockup v67), with two contrast fixes the design itself
// misses: the tertiary text grey (--muted-foreground-soft) is darker in day
// and lighter in night than the design's #757D8C / #767D8B, which measured
// 3.4–4.2:1 on several surfaces. --icon-faint is the design's unnamed fourth
// grey, for icons and dividers only (3:1, WCAG 1.4.11).

const HARBOR2: Record<Theme, Record<string, string>> = {
  day: {
    background: "#FFFFFF",
    sidebar: "#F3F4F6",
    card: "#FFFFFF",
    popover: "#FFFFFF",
    muted: "#F8F9FA",
    "surface-subtle": "#F8F9FA",
    "surface-raised": "#FFFFFF",
    foreground: "#0C111B",
    "muted-foreground": "#4B5363",
    "muted-foreground-soft": "#616875",
    "icon-faint": "#7E8797",
    border: "#E4E6EA",
    "sidebar-border": "#E4E6EA",
    "line-strong": "#D2D6DC",
    success: "#157A45",
    warn: "#8A5A00",
    destructive: "#C0261B",
    "chip-ok-fg": "#157A45",
    "chip-ok-bg": "#E5F4EC",
    "chip-warn-fg": "#8A5A00",
    "chip-warn-bg": "#FCF1DC",
    "chip-danger-fg": "#C0261B",
    "chip-danger-bg": "#FCEAE8",
    "chip-violet-fg": "#6544D6",
    "chip-violet-bg": "#F0EBFD",
  },
  night: {
    background: "#0F1013",
    sidebar: "#0A0B0D",
    card: "#181A1F",
    popover: "#181A1F",
    muted: "#1E2127",
    "surface-subtle": "#0F1013",
    "surface-raised": "#1E2127",
    foreground: "#ECEEF2",
    "muted-foreground": "#A4AAB6",
    "muted-foreground-soft": "#9096A1",
    "icon-faint": "#6F7683",
    border: "#282B33",
    "sidebar-border": "#282B33",
    "line-strong": "#373B45",
    success: "#4CC38A",
    warn: "#E5A83B",
    destructive: "#F2695C",
    "chip-ok-fg": "#4CC38A",
    "chip-ok-bg": "#10261C",
    "chip-warn-fg": "#E5A83B",
    "chip-warn-bg": "#2B2010",
    "chip-danger-fg": "#F2695C",
    "chip-danger-bg": "#2E1513",
    "chip-violet-fg": "#A28BFA",
    "chip-violet-bg": "#1E1835",
  },
}

describe.each(["day", "night"] as const)("Harbor 2 %s token values", (theme) => {
  it.each(Object.entries(HARBOR2[theme]))("--%s is %s", (name, value) => {
    expect(token(theme, name).toUpperCase()).toBe(value)
  })
})

describe.each(["day", "night"] as const)("Harbor 2 %s contrast matrix", (theme) => {
  const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name))
  const SURFACES = ["background", "sidebar", "card", "muted", "surface-subtle", "surface-raised"]
  // Hover is translucent foreground (--row-hover-bg, 4 %) over a surface;
  // selection is the opaque accent tint (--selection-bg), so it is checked
  // for every accent.
  const hovered = (surface: string) =>
    luminanceFromRgb(blend(tokenRgb(theme, "foreground"), 0.04, tokenRgb(theme, surface)))
  const TEXT = ["foreground", "muted-foreground", "muted-foreground-soft", "success", "warn", "destructive"]

  it("row hover is 4 % foreground and selection is the accent tint", () => {
    expect(token(theme, "row-hover-bg")).toBe("color-mix(in srgb, var(--foreground) 4%, transparent)")
    expect(block(theme)).toMatch(/--selection-bg:\s*var\(--brand-tint\);/)
  })

  it.each(TEXT)("text %s ≥ 4.5:1 on every surface and on its hover", (text) => {
    for (const s of SURFACES) {
      expect(contrast(lum(text), lum(s)), `${text} on ${s}`).toBeGreaterThanOrEqual(4.5)
      expect(contrast(lum(text), hovered(s)), `${text} on hovered ${s}`).toBeGreaterThanOrEqual(4.5)
    }
  })

  it.each(ACCENT_IDS)("every text token ≥ 4.5:1 on a selected row (accent %s)", (accent) => {
    const tint = luminanceFromRgb(tokenRgb(theme, "selection-bg", accent))
    for (const text of TEXT) {
      expect(contrast(lum(text), tint), `${text} on ${accent} selection`).toBeGreaterThanOrEqual(4.5)
    }
  })

  it("icon-faint ≥ 3:1 on every surface (icons and dividers only, never text)", () => {
    for (const s of SURFACES) expect(contrast(lum("icon-faint"), lum(s)), `icon-faint on ${s}`).toBeGreaterThanOrEqual(3)
  })

  it("control-border ≥ 3:1 on every surface (WCAG 1.4.11, ODCH-16)", () => {
    // scripts/check-control-accessibility.tsx measures the same thing in a
    // browser in CI; it caught #8792AB at 2.96:1 on the day sidebar ground.
    for (const s of SURFACES) expect(contrast(lum("control-border"), lum(s)), `control-border on ${s}`).toBeGreaterThanOrEqual(3)
  })

  it.each(["ok", "warn", "danger", "violet"])("chip %s text ≥ 4.5:1 on its fill and on card", (tone) => {
    expect(contrast(lum(`chip-${tone}-fg`), lum(`chip-${tone}-bg`))).toBeGreaterThanOrEqual(4.5)
    expect(contrast(lum(`chip-${tone}-fg`), lum("card"))).toBeGreaterThanOrEqual(4.5)
  })
})

// COM-04 (#3481, PRD TOK-08): charts by crew or agent need more than the five
// --chart-* slots. --series-1..8 is the validated set: slots 1–5 are the
// chart slots unchanged (a series keeps its colour), every slot is ≥ 3:1
// (WCAG 1.4.11) on every surface in both schemes, and no two slots are
// closer than ΔE 10 (OKLab ×100), so neighbours in a legend stay apart.
function oklabOf(theme: Theme, name: string): [number, number, number] {
  const value = token(theme, name)
  const ok = value.match(/^oklch\(([\d.]+)\s+([\d.]+)\s+([\d.]+)\)$/)
  if (ok) {
    const [l, c, h] = [Number(ok[1]), Number(ok[2]), (Number(ok[3]) * Math.PI) / 180]
    return [l, c * Math.cos(h), c * Math.sin(h)]
  }
  // sRGB hex → OKLab
  const [r, g, b] = hexToRgb(value).map(srgbChannelToLinear)
  const l = Math.cbrt(0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b)
  const m = Math.cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b)
  const s = Math.cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b)
  return [
    0.2104542553 * l + 0.793617785 * m - 0.0040720468 * s,
    1.9779984951 * l - 2.428592205 * m + 0.4505937099 * s,
    0.0259040371 * l + 0.7827717662 * m - 0.808675766 * s,
  ]
}

describe.each(["day", "night"] as const)("%s chart series palette", (theme) => {
  const SERIES = Array.from({ length: 8 }, (_, i) => `series-${i + 1}`)
  const SURFACES = ["background", "sidebar", "card", "muted", "surface-subtle", "surface-raised"]
  const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name))

  it.each([1, 2, 3, 4, 5])("series-%i is the chart slot of the same number", (n) => {
    expect(token(theme, `series-${n}`)).toBe(token(theme, `chart-${n}`))
  })

  it.each(SERIES)("%s ≥ 3:1 on every surface", (series) => {
    for (const s of SURFACES) expect(contrast(lum(series), lum(s)), `${series} on ${s}`).toBeGreaterThanOrEqual(3)
  })

  it("no two series are closer than ΔE 10", () => {
    for (let i = 0; i < SERIES.length; i++) {
      for (let j = i + 1; j < SERIES.length; j++) {
        const [a, b] = [oklabOf(theme, SERIES[i]), oklabOf(theme, SERIES[j])]
        const d = Math.hypot(a[0] - b[0], a[1] - b[1], a[2] - b[2]) * 100
        expect(d, `${SERIES[i]} vs ${SERIES[j]}`).toBeGreaterThanOrEqual(10)
      }
    }
  })

  it("the series are Tailwind colours (bg-series-1 …)", () => {
    for (const series of SERIES) expect(css).toContain(`--color-${series}: var(--${series});`)
  })
})

// App banners (components/layout/app-banners.tsx, Harbor 2 G09): the sentence
// is --foreground on the tone's chip fill in both themes, and the icon is the
// chip's own ink. The runtime banner used to paint --warn text on a --warn
// fill, which reads as nothing at all.
describe.each(["day", "night"] as const)("app banner tones — %s theme", (theme) => {
  it.each(ACCENT_IDS)("banner text ≥ 4.5:1 and icon ≥ 3:1 on every tone (accent %s)", (accent) => {
    const lum = (name: string) => luminanceFromRgb(tokenRgb(theme, name, accent))
    for (const tone of ["warn", "ok", "info"]) {
      expect(contrast(lum("foreground"), lum(`chip-${tone}-bg`)), `foreground on ${tone} banner`).toBeGreaterThanOrEqual(4.5)
      expect(contrast(lum(`chip-${tone}-fg`), lum(`chip-${tone}-bg`)), `${tone} icon on its banner`).toBeGreaterThanOrEqual(3)
    }
  })

  it("the banner rules in globals.css use exactly those pairs", () => {
    expect(css).toMatch(/\.page-banner\s*\{[^}]*color:\s*var\(--foreground\)/)
    for (const tone of ["warn", "ok", "info"]) {
      expect(css).toMatch(new RegExp(`\\.page-banner-${tone}\\s*\\{\\s*background:\\s*var\\(--chip-${tone}-bg\\);\\s*\\}`))
      expect(css).toMatch(new RegExp(`\\.page-banner-${tone} > svg\\s*\\{\\s*color:\\s*var\\(--chip-${tone}-fg\\);\\s*\\}`))
    }
  })
})

// A Sheet and an .xlsx file read as Excel, in green, everywhere (icon, panel accent, chip, card).
// --sheet is a glyph and text colour, so it reads on the card and on its own soft fill, in both themes.
describe("Sheet identity", () => {
  it.each(["day", "night"] as const)("text-sheet on card and on bg-sheet-soft ≥ 4.5:1 (%s)", (theme) => {
    const sheet = luminanceFromRgb(tokenRgb(theme, "sheet"))
    expect(contrast(sheet, luminanceFromRgb(tokenRgb(theme, "card")))).toBeGreaterThanOrEqual(4.5)
    expect(contrast(sheet, luminanceFromRgb(tokenRgb(theme, "sheet-soft")))).toBeGreaterThanOrEqual(4.5)
  })
  it("maps both to utilities", () => {
    expect(css).toContain("--color-sheet: var(--sheet);")
    expect(css).toContain("--color-sheet-soft: var(--sheet-soft);")
  })
})

describe("Crewship mark colour", () => {
  // The sail is the logo: always the default blue accent, whatever accent is picked.
  // In file order: the light :root block, the .dark block, then the print reset.
  const marks = [...css.matchAll(/--mark:\s*(#[0-9A-Fa-f]{6});/g)].map((m) => m[1])
  it("matches the blue accent in light and dark", () => {
    const light = accentBlock(accentsCss, "blue", "light").get("brand")
    expect(marks).toEqual([light, accentBlock(accentsCss, "blue", "dark").get("brand"), light])
  })
  it("is never set by an accent block", () => {
    expect(accentsCss).not.toMatch(/--mark:/)
  })
  it("is exposed to Tailwind as fill-mark and text-mark", () => {
    expect(css).toContain("--color-mark: var(--mark);")
  })
})
