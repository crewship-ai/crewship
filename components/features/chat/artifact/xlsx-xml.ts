import { Parser } from "saxen"
import { workbookRefusal, workbookSecurity, XLSX_LIMITS } from "./xlsx-archive"

export const localName = (name: string) => name.slice(name.lastIndexOf(":") + 1)
export const xmlEscape = (value: string) => value.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;").replace(/'/g, "&apos;")
export const xmlBytes = (value: string) => new TextEncoder().encode(value)

/** Not an error: a reading limit was reached, and what was read so far stands. */
export class StopReading extends Error {
  constructor(reason: string) { super(reason); this.name = "StopReading" }
}

export interface XmlBudget { nodes: number }
interface XmlHooks {
  open?: (name: string, attributes: Record<string, string>, stack: string[]) => void
  close?: (name: string, stack: string[]) => void
  text?: (value: string, stack: string[]) => void
}

/** Drops a multi-byte character cut off at the end of a part that was cut. */
export function trimPartialUtf8(bytes: Uint8Array): Uint8Array {
  let end = bytes.length, back = 0
  while (end > 0 && back < 3 && (bytes[end - 1] & 0xc0) === 0x80) { end--; back++ }
  if (end === 0) return bytes
  const lead = bytes[end - 1], need = lead >= 0xf0 ? 4 : lead >= 0xe0 ? 3 : lead >= 0xc0 ? 2 : 1
  return need > back + 1 ? bytes.subarray(0, end - 1) : bytes
}

export function decodeWorkbookXml(bytes: Uint8Array): string {
  let xml: string
  try { xml = new TextDecoder("utf-8", { fatal: true }).decode(bytes) }
  catch { throw workbookRefusal("Workbook XML is not valid UTF-8.") }
  // Entity declarations are the one XML feature the preview never reads past.
  if (/<!DOCTYPE|<!ENTITY/i.test(xml)) throw workbookSecurity("Workbook XML declarations are not supported.")
  return xml
}

/** Strict bounded preflight; no DTD, entity declarations, recovery or network. */
export function inspectWorkbookXml(bytes: Uint8Array, budget: XmlBudget, hooks: XmlHooks = {}): void {
  const xml = decodeWorkbookXml(bytes)
  const stack: string[] = []
  let roots = 0
  const parser = new Parser()
  parser.on("error", () => { throw workbookRefusal("Workbook XML is corrupt.") })
  parser.on("warn", () => { throw workbookRefusal("Workbook XML is malformed.") })
  parser.on("attention", () => { throw workbookSecurity("Workbook XML declarations are not supported.") })
  parser.on("openTag", (rawName, getAttributes, decode) => {
    const name = localName(rawName)
    if (!stack.length && ++roots > 1) throw workbookRefusal("Workbook XML has multiple roots.")
    if (++budget.nodes > XLSX_LIMITS.xmlNodes || stack.length >= XLSX_LIMITS.xmlDepth) throw new StopReading("Workbook XML exceeds the complexity limit.")
    const source = getAttributes(), attributes: Record<string, string> = Object.create(null)
    if (Object.keys(source).length > 64) throw workbookRefusal("Workbook XML exceeds the attribute limit.")
    for (const [key, value] of Object.entries(source)) {
      if (key === "xmlns" || key.startsWith("xmlns:")) continue
      const decoded = decode(value)
      if (decoded.length > XLSX_LIMITS.cellCharacters || /[\x00-\x08\x0b\x0c\x0e-\x1f]/.test(decoded)) throw workbookRefusal("Workbook XML attribute is unsupported.")
      attributes[localName(key)] = decoded
    }
    stack.push(name)
    hooks.open?.(name, attributes, stack)
  })
  parser.on("closeTag", rawName => {
    const name = localName(rawName)
    if (stack.at(-1) !== name) throw workbookRefusal("Workbook XML tags are corrupt.")
    hooks.close?.(name, stack)
    stack.pop()
  })
  const text = (value: string) => {
    if (!stack.length && value.trim()) throw workbookRefusal("Workbook XML has text outside its root.")
    if (/[\x00-\x08\x0b\x0c\x0e-\x1f]/.test(value)) throw workbookRefusal("Workbook XML text is unsupported.")
    hooks.text?.(value, stack)
  }
  parser.on("text", (value, decode) => text(decode(value)))
  parser.on("cdata", text)
  parser.parse(xml)
  if (stack.length || roots !== 1) throw workbookRefusal("Workbook XML is incomplete.")
}
