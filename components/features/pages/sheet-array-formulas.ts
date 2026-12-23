/**
 * The cells of a workbook file that hold an array formula, so the person hears before the first edit that a
 * change of their results cannot be saved here yet. Read in this page from the file the editor has anyway:
 * nothing is asked of the server and no cell content is kept. Inflating is the browser's own, off this thread,
 * and a worksheet is read as it arrives, never held whole.
 */
export interface SheetArrayFormulas { cells: string[]; count: number }

/** How many cells are named; `count` says how many there are. */
export const SHEET_ARRAY_CELL_LIMIT = 20
/** More than this, unpacked, is not looked at: the warning is a help, not a check. */
const EXPANDED_LIMIT = 128 * 1024 * 1024
/** The list of sheets and its links are held whole, so they are kept smaller. */
const DIRECTORY_LIMIT = 8 * 1024 * 1024
/** A tag longer than this is no formula: every new piece would search it again from its start. */
const TAG_LIMIT = 1024 * 1024

export interface Entry { offset: number; size: number; compression: number }

/** The parts of a ZIP by name, from its directory; null for anything this does not cover. */
function directory(bytes: Uint8Array): Map<string, Entry> | null {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength), names = new TextDecoder()
  let end = -1
  for (let at = bytes.length - 22; at >= Math.max(0, bytes.length - 65_557); at--) if (view.getUint32(at, true) === 0x06054b50) { end = at; break }
  if (end < 0) return null
  const out = new Map<string, Entry>()
  let at = view.getUint32(end + 16, true)
  for (let left = view.getUint16(end + 10, true); left > 0; left--) {
    if (at + 46 > end || view.getUint32(at, true) !== 0x02014b50) return null
    const nameLength = view.getUint16(at + 28, true), local = view.getUint32(at + 42, true)
    if (local + 30 > bytes.length || view.getUint32(local, true) !== 0x04034b50) return null
    const offset = local + 30 + view.getUint16(local + 26, true) + view.getUint16(local + 28, true), size = view.getUint32(at + 20, true)
    if (offset + size > bytes.length) return null
    out.set(names.decode(bytes.subarray(at + 46, at + 46 + nameLength)), { offset, size, compression: view.getUint16(at + 10, true) })
    at += 46 + nameLength + view.getUint16(at + 30, true) + view.getUint16(at + 32, true)
  }
  return out
}

/** One part as text, piece by piece, until `piece` says it has seen enough. */
export async function readPart(bytes: Uint8Array, entry: Entry, piece: (text: string) => unknown, budget: { left: number }, signal?: AbortSignal): Promise<void> {
  const data = new Blob([bytes.subarray(entry.offset, entry.offset + entry.size) as Uint8Array<ArrayBuffer>]).stream()
  if (entry.compression !== 0 && entry.compression !== 8) throw Error("unsupported_compression")
  const reader = (entry.compression === 0 ? data : data.pipeThrough(new DecompressionStream("deflate-raw"))).getReader(), text = new TextDecoder()
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    try {
      signal?.throwIfAborted()
      if ((budget.left -= value.byteLength) < 0) throw Error("too_large")
      if (piece(text.decode(value, { stream: true })) === true) { void reader.cancel().catch(() => {}); return }
    } catch (error) { void reader.cancel().catch(() => {}); throw error }
  }
}

export const attribute = (tag: string, name: string) => new RegExp(`\\s(?:\\w+:)?${name}\\s*=\\s*(?:"([^"]*)"|'([^']*)')`).exec(tag)?.slice(1).find(v => v !== undefined)
const ENTITIES: Record<string, string> = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" }
export const plain = (value: string) => value.replace(/&(?:#x([0-9a-f]+)|#(\d+)|(\w+));/gi, (all, hex, decimal, name) => name ? ENTITIES[name] ?? all : String.fromCodePoint(parseInt(hex ?? decimal, hex ? 16 : 10)))
export const sheetName = (name: string) => /^[A-Za-z_][A-Za-z0-9_]*$/.test(name) ? name : `'${name.replace(/'/g, "''")}'`

// `<` ends the search too: else text full of tag starts without an end is searched again from each of them.
const FORMULA = /<(?:\w+:)?f\s[^<>]*>/g

/** The worksheets of a workbook file in their order, with its list of sheets and its styles; null for a file this does not cover. */
export async function openWorkbook(bytes: Uint8Array, signal?: AbortSignal, withStyles = false) {
  if (typeof DecompressionStream === "undefined") return null
  const parts = directory(bytes), book = parts?.get("xl/workbook.xml"), links = parts?.get("xl/_rels/workbook.xml.rels")
  if (!parts || !book || !links) return null
  const small = { left: DIRECTORY_LIMIT }
  let workbook = "", relations = ""
  await readPart(bytes, book, text => { workbook += text }, small, signal)
  await readPart(bytes, links, text => { relations += text }, small, signal)
  const targets = new Map<string, string>()
  for (const [tag] of relations.matchAll(/<(?:\w+:)?Relationship\s[^<>]*>/g)) {
    const id = attribute(tag, "Id"), target = attribute(tag, "Target")
    if (id && target) targets.set(id, target.startsWith("/") ? target.slice(1) : `xl/${target}`)
  }
  const sheets: Array<{ name: string; part: Entry }> = []
  for (const [tag] of workbook.matchAll(/<(?:\w+:)?sheet\s[^<>]*>/g)) {
    const name = attribute(tag, "name"), part = parts.get(targets.get(/\s\w+:id\s*=\s*["']([^"']*)["']/.exec(tag)?.[1] ?? "") ?? "")
    if (name !== undefined && part) sheets.push({ name: plain(name), part })
  }
  const look = withStyles ? parts.get("xl/styles.xml") : undefined
  let styles = ""
  if (look) await readPart(bytes, look, text => { styles += text }, small, signal)
  return { sheets, workbook, styles, budget: { left: EXPANDED_LIMIT } }
}

/** null: the file could not be read here, or `signal` ended it, which says nothing about its formulas. */
export async function readArrayFormulas(bytes: Uint8Array, signal?: AbortSignal): Promise<SheetArrayFormulas | null> {
  try {
    const book = await openWorkbook(bytes, signal)
    if (!book) return null
    const out: SheetArrayFormulas = { cells: [], count: 0 }
    for (const { name, part } of book.sheets) {
      let rest = ""
      await readPart(bytes, part, piece => {
        const text = rest + piece
        // A tag cut at the end of this piece is read with the next one.
        const cut = text.lastIndexOf("<"), whole = cut < 0 || text.indexOf(">", cut) >= 0
        rest = whole ? "" : text.slice(cut)
        if (rest.length > TAG_LIMIT) throw Error("too_large")
        if (!/["']array["']/.test(text)) return
        for (const [formula] of (whole ? text : text.slice(0, cut)).matchAll(FORMULA)) {
          if (attribute(formula, "t") !== "array") continue
          out.count++
          if (out.cells.length < SHEET_ARRAY_CELL_LIMIT) out.cells.push(`${sheetName(name)}!${(attribute(formula, "ref") ?? "").split(":")[0]}`)
        }
      }, book.budget, signal)
    }
    return out
  } catch {
    return null
  }
}

/** What the person reads before the first edit; "" when there is nothing to say. */
export function arrayFormulaText(found: SheetArrayFormulas | null | undefined): string {
  if (!found?.count) return ""
  const named = found.cells.slice(0, 3), more = found.count - named.length
  const where = more > 0 ? `${named.join(", ")} and ${more} more ${more === 1 ? "cell" : "cells"}` : named.length > 1 ? `${named.slice(0, -1).join(", ")} and ${named.at(-1)}` : named[0]
  return `${where} ${found.count === 1 ? "holds an array formula" : "hold array formulas"}. A change that alters ${found.count === 1 ? "its result" : "their results"} can't be saved here yet.`
}
