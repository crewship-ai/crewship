import { contrastRatio } from "@/components/features/artifacts/design-system/contrast"
import type { AppTheme } from "./check"

/** The least contrast of text, WCAG 2 AA. */
const READABLE = 4.5
/** The background of each mode that leaves an accent the least room; app-kit.css has none closer to it. */
const SURFACE = { light: "#ECECE8", dark: "#26282F" }
const DEFAULT_ACCENT: Record<NonNullable<AppTheme["style"]>, string> = { clean: "#0E6BE8", editorial: "#7A4B2A", vivid: "#6D28D9", crewship: "#1B75FE" }

function mix(color: string, toward: string, share: number): string {
  const channel = (from: number) => {
    const a = parseInt(color.slice(from, from + 2), 16), b = parseInt(toward.slice(from, from + 2), 16)
    return Math.round(a + (b - a) * share).toString(16).padStart(2, "0")
  }
  return `#${channel(1)}${channel(3)}${channel(5)}`
}

/** The nearest shade of a valid #rrggbb that can be read on the mode's surfaces. */
export function readableAccent(accent: string, mode: "light" | "dark"): string {
  const toward = mode === "light" ? "#000000" : "#ffffff"
  for (let share = 0; share < 1; share += 0.05) {
    const shade = mix(accent, toward, share)
    if (contrastRatio(shade, SURFACE[mode]) >= READABLE) return shade
  }
  return toward
}

/** What app-kit.css draws a checked theme from: closed words, and two colours computed here. */
export function themeAttributes(theme: AppTheme) {
  const style = theme.style ?? "clean", accent = theme.accent ?? DEFAULT_ACCENT[style]
  return {
    "data-app-style": style, "data-app-radius": theme.radius ?? (style === "editorial" ? "none" : "large"), "data-app-mode": theme.mode ?? "auto", "data-app-density": theme.density ?? "comfortable",
    style: { "--app-accent-light": readableAccent(accent, "light"), "--app-accent-dark": readableAccent(accent, "dark") } as Record<string, string>,
  }
}
