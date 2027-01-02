import type { DashboardCollection, DashboardDocument } from "@/lib/pages/artifact-dashboard"
import type { ColumnFormat, RowsSource } from "./check"
import { WORDS, type AppLanguage } from "./language"

/*
 * How an App reads and writes values. Where Pages prints a payload as it was
 * sent, an App writes numbers and dates in its own language.
 */

export type Scalar = string | number | boolean | null

/** A field is a literal name of the document's own; anything but a plain value counts as no value. */
export function valueOf(document: DashboardDocument | undefined, field: string | undefined): Scalar {
  if (!document || field === undefined || !Object.hasOwn(document.value, field)) return null
  const value = document.value[field]
  return typeof value === "string" || typeof value === "boolean" || typeof value === "number" && Number.isFinite(value) ? value : null
}
export function numberOf(document: DashboardDocument | undefined, field: string | undefined): number | null {
  const value = valueOf(document, field)
  return typeof value === "number" ? value : null
}
const byId = (a: DashboardDocument, b: DashboardDocument) => a.id < b.id ? -1 : a.id > b.id ? 1 : 0

/**
 * The rows a block shows and how many there are. Only rows the server gave
 * this reader are here, so the count never tells of others. Equal values
 * keep the order of their record keys, and a row without the value comes last
 * in either direction.
 */
export function rowsOf(collection: DashboardCollection | undefined, source: RowsSource, max: number, compare = WRITERS.en.compare): { rows: DashboardDocument[]; total: number } {
  const all = [...(collection?.documents ?? [])].sort(byId)
  if (source.sort) {
    const down = source.sort.startsWith("-"), field = down ? source.sort.slice(1) : source.sort
    all.sort((a, b) => {
      const x = valueOf(a, field), y = valueOf(b, field)
      if (x === null || y === null) return x === y ? 0 : x === null ? 1 : -1
      // Numbers before words, so a column with both still has one order.
      const order = typeof x === "number" && typeof y === "number" ? x - y : typeof x === "number" ? -1 : typeof y === "number" ? 1 : compare(String(x), String(y))
      return down ? -order : order
    })
  }
  return { rows: all.slice(0, Math.min(source.limit ?? max, max)), total: all.length }
}

/** A moment with its time zone, or null for anything else. */
function momentOf(written: string): Date | null {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:\d{2})$/.test(written)) return null
  const at = new Date(written)
  return Number.isNaN(at.getTime()) ? null : at
}

/** How an App in one language writes values. */
function writer(lang: AppLanguage) {
  const words = WORDS[lang]
  const plain = new Intl.NumberFormat(lang, { maximumFractionDigits: 6 })
  const percent = new Intl.NumberFormat(lang, { style: "percent", maximumFractionDigits: 2 })
  const brief = new Intl.NumberFormat(lang, { maximumSignificantDigits: 4 })
  const compact = new Intl.NumberFormat(lang, { notation: "compact", maximumSignificantDigits: 3 })
  const day = new Intl.DateTimeFormat(lang, { dateStyle: "medium", timeZone: "UTC" })
  const localDay = new Intl.DateTimeFormat(lang, { dateStyle: "medium" })
  const moment = new Intl.DateTimeFormat(lang, { dateStyle: "medium", timeStyle: "short" })

  /** 0.15 is 15 %. */
  const number = (value: number, format: "number" | "percent" = "number") => (format === "percent" ? percent : plain).format(value)
  /**
   * A value in the format its column asks for. `date` is a day, the same in every
   * time zone; `datetime` is a moment in the reader's own. A value that is
   * something else is shown as it was written, never as a guess.
   */
  const value = (written: Exclude<Scalar, null>, format: ColumnFormat = "text"): string => {
    if (typeof written === "boolean") return written ? words.yes : words.no
    if (typeof written === "number") return format === "percent" || format === "number" ? number(written, format) : String(written)
    if (format === "date" && /^\d{4}-\d{2}-\d{2}$/.test(written)) {
      const at = new Date(`${written}T00:00:00Z`)
      // 30 February parses as a day in March in some engines.
      if (!Number.isNaN(at.getTime()) && at.toISOString().startsWith(written)) return day.format(at)
    }
    const at = format === "datetime" ? momentOf(written) : null
    return at ? moment.format(at) : written
  }
  return {
    number, value,
    /** The day of a `date`, or of a moment as the reader's calendar has it. */
    day: (written: string): string => { const at = momentOf(written); return at ? localDay.format(at) : value(written, "date") },
    /** For the small numbers of a chart. Thousands stay whole: "1.1K" beside a unit that is already thousands misleads. */
    short: (written: number) => (Math.abs(written) < 10_000 ? brief : compact).format(written),
    /** Words to show, or null when there is nothing to read. */
    text: (document: DashboardDocument | undefined, field: string | undefined): string | null => {
      const written = valueOf(document, field)
      return written === null || typeof written === "string" && !written.trim() ? null : value(written)
    },
    size: (bytes: number) => bytes < 1024 * 1024 ? `${brief.format(Math.max(1, Math.round(bytes / 1024)))} KB` : `${brief.format(Math.round(bytes / 1024 / 102.4) / 10)} MB`,
    compare: new Intl.Collator(lang, { numeric: true, sensitivity: "base" }).compare,
  }
}
export type AppWriter = ReturnType<typeof writer>
export const WRITERS: Record<AppLanguage, AppWriter> = { en: writer("en"), cs: writer("cs") }
