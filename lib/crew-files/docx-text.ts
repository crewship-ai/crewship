import { unzipSync, strFromU8 } from "fflate"

/** A Word document as text blocks: enough to see what it says, never its layout. */
export type DocxBlock = { kind: "heading"; level: number; text: string } | { kind: "paragraph"; text: string } | { kind: "table"; rows: string[][] }

const W = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
/** Past this the preview stops reading: a preview, not a converter. */
export const DOCX_PREVIEW_LIMIT = { compressedBytes: 10 * 1024 * 1024, documentBytes: 20 * 1024 * 1024, blocks: 2000 }

// Walked by local name and namespace: getElementsByTagNameNS is not reliable on every DOM this runs in.
const all = (node: Element) => Array.from(node.getElementsByTagName("*")).filter(el => el.namespaceURI === W)
const child = (node: Element, name: string) => Array.from(node.children).find(el => el.namespaceURI === W && el.localName === name)

const textOf = (node: Element) => {
  let out = ""
  for (const el of all(node)) {
    if (el.localName === "t") out += el.textContent ?? ""
    else if (el.localName === "tab") out += "\t"
    else if (el.localName === "br") out += "\n"
  }
  return out
}

/** Reads word/document.xml from a .docx. Throws when the file is not a Word document or is too large to preview. */
export function readDocxBlocks(bytes: Uint8Array): DocxBlock[] {
  if (bytes.byteLength > DOCX_PREVIEW_LIMIT.compressedBytes) throw new Error("This document is too large to preview. Download it instead.")
  let files: Record<string, Uint8Array>
  try { files = unzipSync(bytes, { filter: f => f.name === "word/document.xml" && f.originalSize <= DOCX_PREVIEW_LIMIT.documentBytes }) }
  catch { throw new Error("This file is not a Word document this preview can read.") }
  const xml = files["word/document.xml"]
  if (!xml) throw new Error("This file is not a Word document this preview can read.")
  const doc = new DOMParser().parseFromString(strFromU8(xml), "application/xml")
  if (doc.getElementsByTagName("parsererror").length) throw new Error("This file is not a Word document this preview can read.")
  const body = child(doc.documentElement, "body")
  const out: DocxBlock[] = []
  for (const node of body ? Array.from(body.children) : []) {
    if (out.length >= DOCX_PREVIEW_LIMIT.blocks) break
    if (node.namespaceURI !== W) continue
    if (node.localName === "p") {
      const styleEl = all(node).find(el => el.localName === "pStyle")
      const style = styleEl?.getAttributeNS(W, "val") || styleEl?.getAttribute("w:val") || ""
      const heading = /^(Heading|Nadpis)(\d)$/i.exec(style) ?? (/^Title$/i.test(style) ? [style, "", "1"] : null)
      const text = textOf(node)
      out.push(heading ? { kind: "heading", level: Math.min(Number(heading[2]) || 1, 4), text } : { kind: "paragraph", text })
    } else if (node.localName === "tbl") {
      const rows = Array.from(node.children).filter(r => r.localName === "tr").map(r => Array.from(r.children).filter(c => c.localName === "tc").map(textOf))
      out.push({ kind: "table", rows })
    }
  }
  return out
}
