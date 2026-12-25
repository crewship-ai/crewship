import { attribute, openWorkbook, plain, readPart, sheetName } from "./sheet-array-formulas"

/**
 * What a person's save stored other than they probably meant: a number, date or amount written the European
 * way that stayed text, and a date whose day and month could be swapped. Read in this page from the file that
 * was just saved, only the cells that save changed. It never blocks a save or changes a cell, and the content
 * goes nowhere but into the sentence shown to the person who typed it.
 */
export type SheetEntry = { sheet: string; row: number; col: number } & (
  | { kind: "number" | "percent" | "amount" | "date"; type: string; /** It can be a code as well. */ unsure?: true }
  | { kind: "swapped"; shown: string; other: string; type: string })
export interface SheetEntries { found: SheetEntry[]; /** More were left out. */ more: boolean; /** The workbook has more than one sheet, so cells are named with theirs. */ sheets: boolean }

const ENTRY_LIMIT = 200
/** A row longer than this is not looked at. */
const ROW_LIMIT = 1024 * 1024
/** A longer number format is not read; Excel keeps them to 255 characters. */
const FORMAT_LIMIT = 1000
const MONTHS = ["January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"]
const two = (n: number) => String(n).padStart(2, "0")
const iso = (y: number, m: number, d: number) => `${y}-${two(m)}-${two(d)}`

// A comma with one or two digits, or after groups of three: 1,5 · 1 234,50 · 1.234,50. Without a comma "777 123 456"
// is as likely a phone number, and a leading zero a code; 1 500 and 1 234 567 are mostly a number,
// but can be a code too, so the advice for them has an "if".
const DECIMAL = String.raw`[+-]?(?:0|[1-9]\d*|[1-9]\d{0,2}(?:[ \u00a0\u202f]\d{3})+|[1-9]\d{0,2}(?:\.\d{3})+),\d+`
const WHOLE = String.raw`[+-]?(?:0|[1-9]\d*|[1-9]\d{0,2}(?:[ \u00a0\u202f]\d{3})+|[1-9]\d{0,2}(?:\.\d{3})+)(?:,-{1,2})?`
const CURRENCY = String.raw`(?:Kč|CZK|€|EUR|zł|PLN)`
const NUMBER = new RegExp(`^${DECIMAL}$`), PERCENT = new RegExp(`^(${DECIMAL})\\s?%$`)
const AMOUNT = new RegExp(`^(?:(${DECIMAL}|${WHOLE})\\s?${CURRENCY}|${CURRENCY}\\s?(${DECIMAL}|${WHOLE}))$`)
const DATE = /^(\d{1,2})(?:\.\s?(\d{1,2})\.\s?|\/(\d{1,2})\/|-(\d{1,2})-)(\d{4})$/
const SPACED = /^[+-]?(?:[1-9]\d{0,2}[ \u00a0\u202f]\d{3}|[1-9](?:[ \u00a0\u202f]\d{3}){2})$/
// 99.90 Kč · Kč 1,234.50: the decimal point is right, only the currency keeps it text.
const POINT = String.raw`[+-]?(?:0|[1-9]\d*|[1-9]\d{0,2}(?:,\d{3})+)\.\d{1,2}`
const POINT_AMOUNT = new RegExp(`^(?:(${POINT})\\s?${CURRENCY}|${CURRENCY}\\s?(${POINT}))$`)
const canonical = (text: string) => text.replace(/,-+$/, "").replace(/[.\s\u00a0\u202f]/g, "").replace(",", ".")

/** What a text was probably meant as and how to type it here; undefined unless it is clear. */
export function europeanEntry(raw: string): { kind: "number" | "percent" | "amount" | "date"; type: string; unsure?: true } | undefined {
  if (raw.length > 40) return undefined
  const text = raw.trim(), date = DATE.exec(text)
  if (date) {
    const d = Number(date[1]), m = Number(date[2] ?? date[3] ?? date[4]), y = Number(date[5])
    return y >= 1900 && y < 2200 && m >= 1 && m <= 12 && d >= 1 && d <= new Date(Date.UTC(y, m, 0)).getUTCDate() ? { kind: "date", type: iso(y, m, d) } : undefined
  }
  if (NUMBER.test(text)) return { kind: "number", type: canonical(text) }
  if (SPACED.test(text)) return { kind: "number", type: canonical(text), unsure: true }
  const percent = PERCENT.exec(text)
  if (percent) return { kind: "percent", type: `${canonical(percent[1])}%` }
  const point = POINT_AMOUNT.exec(text)
  if (point) return { kind: "amount", type: (point[1] ?? point[2]).replace(/,/g, "") }
  const amount = AMOUNT.exec(text)
  return amount ? { kind: "amount", type: canonical(amount[1] ?? amount[2]) } : undefined
}

interface Range { sheet: string; r0: number; r1: number; c0: number; c1: number }
const column = (letters: string) => [...letters].reduce((n, c) => n * 26 + c.charCodeAt(0) - 64, 0)
const letters = (n: number): string => n > 0 ? letters(Math.floor((n - 1) / 26)) + String.fromCharCode(65 + (n - 1) % 26) : ""
function range(address: string): Range | undefined {
  const m = /^(?:'((?:[^']|'')+)'|([^'!]+))!\$?([A-Z]{1,3})\$?(\d+)(?::\$?([A-Z]{1,3})\$?(\d+))?$/.exec(address)
  if (!m) return undefined
  const c0 = column(m[3]), r0 = Number(m[4])
  return { sheet: m[1]?.replace(/''/g, "'") ?? m[2], c0, r0, c1: m[5] ? column(m[5]) : c0, r1: m[6] ? Number(m[6]) : r0 }
}
const ranges = (touched: string[]) => touched.map(range).filter(r => r !== undefined)

/** Per cell format: whether it shows a day with a month, and whether it keeps what is typed as text. */
function formats(styles: string): Array<{ date: boolean; text: boolean }> {
  const codes = new Map<string, string>()
  for (const [tag] of styles.matchAll(/<(?:\w+:)?numFmt\s[^<>]*>/g)) {
    const code = attribute(tag, "formatCode") ?? ""
    // Cleaned once here, not for every cell format that uses it.
    codes.set(attribute(tag, "numFmtId") ?? "", code.length > FORMAT_LIMIT ? "" : plain(code).replace(/"[^"]*"|\\.|\[[^[\]]*\]/g, "").split(";")[0])
  }
  const from = styles.indexOf("cellXfs"), to = styles.indexOf("cellXfs>", from + 7), cells = from < 0 || to < 0 ? "" : styles.slice(from, to)
  return [...cells.matchAll(/<(?:\w+:)?xf\s[^<>]*>/g)].map(([tag]) => {
    const id = attribute(tag, "numFmtId") ?? "0", code = codes.get(id)
    return { date: code === undefined ? /^(?:14|15|16|22)$/.test(id) : /d/i.test(code) && /m/i.test(code), text: id === "49" || code === "@" || attribute(tag, "quotePrefix") === "1" }
  })
}

function swapped(value: string, date1904: boolean): Pick<Extract<SheetEntry, { kind: "swapped" }>, "shown" | "other" | "type"> | undefined {
  const serial = Math.floor(Number(value))
  if (!Number.isFinite(serial) || serial < (date1904 ? 1 : 61) || serial > 2_958_465) return undefined
  const at = new Date(Date.UTC(date1904 ? 1904 : 1899, date1904 ? 0 : 11, date1904 ? 1 : 30) + serial * 86_400_000)
  const y = at.getUTCFullYear(), m = at.getUTCMonth() + 1, d = at.getUTCDate()
  // 5 May reads the same either way.
  return d <= 12 && d !== m ? { shown: `${d} ${MONTHS[m - 1]} ${y}`, other: `${m} ${MONTHS[d - 1]} ${y}`, type: iso(y, d, m) } : undefined
}

/** null: the file could not be read here, which says nothing about its cells. */
export async function readEntries(bytes: Uint8Array, touched: string[], signal?: AbortSignal): Promise<SheetEntries | null> {
  try {
    const book = await openWorkbook(bytes, signal, true)
    if (!book) return null
    const look = formats(book.styles), changed = ranges(touched), out: SheetEntries = { found: [], more: false, sheets: book.sheets.length > 1 }
    const date1904 = /^(?:1|true)$/.test(attribute(/<(?:\w+:)?workbookPr\s[^<>]*>/.exec(book.workbook)?.[0] ?? "", "date1904") ?? "")
    for (const { name, part } of book.sheets) {
      const here = changed.filter(r => r.sheet === name), last = here.reduce((n, r) => Math.max(n, r.r1), 0)
      if (!here.length || out.more) continue
      const readRow = (row: number, xml: string) => {
        const wanted = here.filter(r => r.r0 <= row && row <= r.r1)
        if (!wanted.length) return
        const cells = [...xml.matchAll(/<(?:\w+:)?c\s[^<>]*>/g)]
        cells.forEach((cell, i) => {
          const col = column(/^[A-Z]+/.exec(attribute(cell[0], "r") ?? "")?.[0] ?? "")
          if (!wanted.some(r => r.c0 <= col && col <= r.c1)) return
          const body = cell[0].endsWith("/>") ? "" : xml.slice(cell.index + cell[0].length, cells[i + 1]?.index).split(/<\/(?:\w+:)?c>/, 1)[0], format = look[Number(attribute(cell[0], "s") ?? 0)]
          if (!body || /<(?:\w+:)?f[\s>/]/.test(body)) return
          const type = attribute(cell[0], "t") ?? "n"
          // The writer stores a changed text in the cell itself; a shared one was there before.
          const text = type === "inlineStr" && !format?.text ? europeanEntry(plain([...body.matchAll(/<(?:\w+:)?t(?:\s[^<>]*)?>([^<]*)</g)].map(t => t[1]).join(""))) : undefined
          const date = type === "n" && format?.date ? swapped(/<(?:\w+:)?v>([^<]*)</.exec(body)?.[1] ?? "", date1904) : undefined
          if (!text && !date) return
          if (out.found.length >= ENTRY_LIMIT) { out.more = true; return }
          out.found.push(text ? { sheet: name, row, col, ...text } : { sheet: name, row, col, kind: "swapped", ...date! })
        })
      }
      let rest = ""
      await readPart(bytes, part, piece => {
        const text = rest + piece, rows = [...text.matchAll(/<(?:\w+:)?row\s[^<>]*>/g)]
        rows.slice(0, -1).forEach((row, i) => readRow(Number(attribute(row[0], "r")), text.slice(row.index, rows[i + 1].index)))
        // The last row may go on in the next piece, and so may a tag cut at the end.
        const open = rows.at(-1)
        rest = text.slice(open?.index ?? Math.max(0, text.lastIndexOf("<")))
        if (rest.length > ROW_LIMIT) throw Error("too_large")
        return out.more || open !== undefined && Number(attribute(open[0], "r")) > last
      }, book.budget, signal)
      const open = /^<(?:\w+:)?row\s[^<>]*>/.exec(rest)
      if (open) readRow(Number(attribute(open[0], "r")), rest)
    }
    return out
  } catch {
    return null
  }
}

/** What was said about dates in this open Sheet: a cell is questioned once, and nothing more after **Got it**. */
export interface DatesTold { cells: Set<string>; quiet: boolean }
export const datesTold = (): DatesTold => ({ cells: new Set(), quiet: false })

/** Of what one save stored, what is worth saying after what was said before; `told` is brought up to date. */
export function newEntries(now: SheetEntries | null, told: DatesTold): SheetEntries | null {
  return now && { ...now, found: now.found.filter(e => {
    if (e.kind !== "swapped") return true
    const key = `${e.row}:${e.col}:${e.sheet}`, said = told.quiet || told.cells.has(key)
    told.cells.add(key)
    return !said
  }) }
}

/** Without the cells of `ranges`, whose value another change replaced. */
export function withoutRanges(now: SheetEntries | null, replaced: Array<{ sheet: string; a1: string }>): SheetEntries | null {
  const out = ranges(replaced.map(r => `'${r.sheet.replace(/'/g, "''")}'!${r.a1}`))
  return now && { ...now, found: now.found.filter(e => !out.some(r => r.sheet === e.sheet && r.r0 <= e.row && e.row <= r.r1 && r.c0 <= e.col && e.col <= r.c1)) }
}

/** The notice after one more save: cells it changed again are judged by what they hold now. */
export function mergeEntries(before: SheetEntries | null, touched: string[], now: SheetEntries | null): SheetEntries | null {
  const again = ranges(touched)
  const kept = before?.found.filter(e => !again.some(r => r.sheet === e.sheet && r.r0 <= e.row && e.row <= r.r1 && r.c0 <= e.col && e.col <= r.c1)) ?? []
  const found = [...now?.found ?? [], ...kept]
  return found.length ? { found: found.slice(0, ENTRY_LIMIT), more: found.length > ENTRY_LIMIT || Boolean(now?.more || kept.length && before?.more), sheets: now?.sheets ?? before?.sheets ?? false } : null
}

const list = (items: string[]) => items.length > 1 ? `${items.slice(0, -1).join(", ")} and ${items.at(-1)}` : items[0]

/** One notice for all of them: what a date became first, then what stayed text. */
export function entryNoticeText({ found, more, sheets }: SheetEntries): string {
  const cell = (e: SheetEntry) => `${sheets ? `${sheetName(e.sheet)}!` : ""}${letters(e.col)}${e.row}`
  const rest = (n: number, what: string) => n > 0 ? ` Check ${more ? "the" : n} other ${what}${n === 1 && !more ? "" : "s"} too.` : ""
  const out: string[] = [], texts = found.filter(e => e.kind !== "swapped"), dates = found.filter(e => e.kind === "swapped")
  // A column typed one way that came out both ways has one cause, so it is said once.
  for (const date of dates) {
    const text = texts.find(e => e.kind === "date" && e.sheet === date.sheet && e.col === date.col)
    if (text) return `${cell(date)} was saved as ${date.shown} and ${cell(text)} as text, because dates are read with the month first here. If you meant ${date.other} in ${cell(date)}, type ${date.type}. Type ${cell(text)} as ${text.type}.${rest(found.length - 2, "cell")}`
  }
  if (dates.length) {
    out.push(`${list(dates.slice(0, 3).map((e, i) => `${cell(e)} ${i ? "" : "was saved "}as ${e.shown}`))}. If you meant ${dates[0].other}${dates.length > 1 ? ` in ${cell(dates[0])}` : ""}, type ${dates[0].type}.${rest(dates.length - 3, "date")}`)
  }
  if (texts.length === 1 && !more) {
    const [e] = texts, meant = { number: "a number", percent: "a percentage", amount: "an amount", date: "a date" }[e.kind]
    const where = e.kind === "date" ? "In a cell with a date format, type" : e.kind === "percent" ? "In a cell with a percentage format, type" : "Type"
    out.push(e.unsure ? `${cell(e)} was saved as text. If you meant a number, type ${e.type}.` : `${cell(e)} was saved as text, not as ${meant}. ${where} ${e.type} instead.`)
  } else if (texts.length) {
    const left = texts.length - 3
    out.push(`${list([...texts.slice(0, 3).map(cell), ...(more ? ["more cells"] : left > 0 ? [`${left} more ${left === 1 ? "cell" : "cells"}`] : [])])} were saved as text${texts.some(e => e.unsure) ? ". If you meant numbers or dates, type" : ", not as numbers or dates. Type"} numbers as 1.5, and dates as 2026-12-23 in cells with a date format.`)
  }
  return out.join(" ")
}
