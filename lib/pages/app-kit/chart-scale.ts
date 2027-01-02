/*
 * The geometry of an App's chart, in CSS pixels: the letters of its axes have
 * one size at every width, so what changes with the width is how many fit.
 */
export const CHART_FONT = 12
/** How wide a text is drawn; `textWidth` stands in where nothing can measure it. */
export type Measure = (text: string) => number
export const textWidth: Measure = text => text.length * 8
/** The least space between two texts beside each other. */
const SPACE = 6

/** Round values from the lowest to the highest one, always with zero, so lengths can be compared. */
export function axisValues(values: readonly number[]): number[] {
  const max = Math.max(0, ...values), min = Math.min(0, ...values)
  if (max === min) return [0, 1]
  const rough = max / 4 - min / 4, power = 10 ** Math.floor(Math.log10(rough))
  const step = ([1, 2, 2.5, 5].find(part => part * power >= rough * 0.999) ?? 10) * power
  const first = Math.floor(min / step + 1e-9), last = Math.ceil(max / step - 1e-9)
  // Multiplied, not added up, so 0.1 + 0.2 never shows; `+ 0` turns -0 into 0.
  return Array.from({ length: last - first + 1 }, (_, index) => Number(((first + index) * step).toPrecision(12)) + 0)
}

function shorten(text: string, room: number, measure: Measure): string {
  if (measure(text) <= room) return text
  let letters = text.length - 1
  while (letters > 1 && measure(`${text.slice(0, letters)}…`) > room) letters--
  return `${text.slice(0, letters)}…`
}

/**
 * The names under the points: every one, or every second, third … counted from
 * the last, which is "now" in most charts. A line keeps whole names and shows
 * fewer; columns are things to tell apart, so their names are shortened first.
 */
export function axisNames(labels: readonly (string | null)[], room: number, whole: boolean, measure: Measure): (string | null)[] {
  const longest = Math.max(1, ...labels.map(label => label ? measure(label) : 0))
  const wanted = Math.min(longest, whole ? 110 : measure("xxxxx"))
  let every = 1
  while (every < labels.length && every * room - SPACE < wanted) every++
  return labels.map((label, index) => !label || (labels.length - 1 - index) % every ? null : shorten(label, every * room - SPACE, measure))
}
