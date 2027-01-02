/** A run of the comparison, in the order of the document. `same`: paragraphs both have, only counted. */
export type WordTextRow = { in: "saved" | "copy"; text: string } | { in: "same"; count: number }
export interface WordTextDiff {
  rows: WordTextRow[]
  /** The text is the same everywhere it could be read. */
  same: boolean
  /** Something in one of them is not text (a picture, a shape) or not known here, so it was not compared. */
  partial: boolean
  /** More differs than is listed. */
  cut: boolean
}

/** What is listed at most, and how much work comparing may take. */
export const MAX_ROWS = 200, MAX_TEXT = 2_000, MAX_CELLS = 4_000_000, MAX_DEPTH = 32

type Read = { lines: string[]; partial: boolean }
const record = (value: unknown): Record<string, unknown> | undefined => value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined

/** Where an object sits in a paragraph's text; the k-th one is `objects[k]`. */
const OBJECT = "\uFFFC"

function readBlocks(blocks: unknown, into: Read, depth = 0) {
  if (!Array.isArray(blocks) || depth > MAX_DEPTH) { into.partial = true; return }
  for (const item of blocks) {
    const block = record(item)
    if (block?.kind === "para" && typeof block.text === "string") {
      const objects = Array.isArray(block.objects) ? block.objects : []
      let at = 0
      into.lines.push(block.text.replaceAll(OBJECT, () => {
        const object = record(objects[at++]), result = object?.type === "field" ? object.result : undefined
        if (typeof result === "string") return result
        into.partial = true
        return ""
      }))
    } else if (block?.kind === "table" && Array.isArray(block.rows)) {
      for (const row of block.rows) {
        const cells = record(row)?.cells
        if (!Array.isArray(cells)) { into.partial = true; continue }
        for (const cell of cells) readBlocks(record(cell)?.blocks, into, depth + 1)
      }
    } else into.partial = true
  }
}

/** The document's paragraphs in order: its body with the cells of its tables, then headers, notes, comments and text boxes. */
function read(bytes: Uint8Array): Read | null {
  try {
    const document = record(JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes)))
    if (!document || !Array.isArray(document.body)) return null
    const into: Read = { lines: [], partial: false }
    readBlocks(document.body, into)
    const parts = document.parts === undefined ? {} : record(document.parts)
    if (!parts) into.partial = true
    else for (const id of Object.keys(parts).sort((a, b) => Number(a) - Number(b))) readBlocks(record(parts[id])?.blocks, into)
    return into
  } catch { return null }
}

/**
 * Compares the text of two Word documents in the editor's own format, paragraph by paragraph. The order and repeated
 * paragraphs count: one that moved is missing in one place and new in another. Null when it can't be compared: one of
 * them can't be read, or they are too large and too different.
 */
export function compareWordText(saved: Uint8Array, copy: Uint8Array): WordTextDiff | null {
  const a = read(saved), b = read(copy)
  if (!a || !b) return null
  const partial = a.partial || b.partial
  let start = 0, endA = a.lines.length, endB = b.lines.length
  while (start < endA && start < endB && a.lines[start] === b.lines[start]) start++
  while (endA > start && endB > start && a.lines[endA - 1] === b.lines[endB - 1]) { endA--; endB-- }
  const rows = endA - start, columns = endB - start, width = columns + 1
  if ((rows + 1) * width > MAX_CELLS) return null
  // The longest common part of what is left, from the end, so the rows come out in order.
  const common = new Uint32Array((rows + 1) * width)
  for (let i = rows - 1; i >= 0; i--) for (let j = columns - 1; j >= 0; j--)
    common[i * width + j] = a.lines[start + i] === b.lines[start + j] ? common[(i + 1) * width + j + 1] + 1 : Math.max(common[(i + 1) * width + j], common[i * width + j + 1])
  const out: WordTextRow[] = []
  let listed = 0, cut = false
  const same = (count: number) => {
    const last = out.at(-1)
    if (!count) return
    if (last?.in === "same") last.count += count
    else out.push({ in: "same", count })
  }
  const differs = (where: "saved" | "copy", text: string) => {
    if (listed++ >= MAX_ROWS) { cut = true; return }
    const letters = text.length > MAX_TEXT ? Array.from(text) : undefined
    if (letters && letters.length > MAX_TEXT) { cut = true; out.push({ in: where, text: `${letters.slice(0, MAX_TEXT).join("")}…` }) }
    else out.push({ in: where, text })
  }
  same(start)
  for (let i = 0, j = 0; (i < rows || j < columns) && listed <= MAX_ROWS;) {
    if (i < rows && j < columns && a.lines[start + i] === b.lines[start + j]) { same(1); i++; j++ }
    else if (i < rows && (j === columns || common[(i + 1) * width + j] >= common[i * width + j + 1])) differs("saved", a.lines[start + i++])
    else differs("copy", b.lines[start + j++])
  }
  if (!cut) same(a.lines.length - endA)
  return { rows: out, same: listed === 0, partial, cut }
}
