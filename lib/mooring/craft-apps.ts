import { strFromU8, unzipSync } from "fflate"

/** The bundled Craft applications, mirroring internal/craftapps/registry.go. Word and Sheet have
 * their own hosts; a file application (PDF, CAD, FigCraft, Presentation) keeps its own native file as each
 * version and is hosted by the generic file editor host over the craft-web-host contract. */
export type CraftFormat = "native" | "workbook" | "file"
export interface CraftFileKind { extension: string; mediaType: string; magic?: Uint8Array; /** The content type of an Office package's main part; its magic is every ZIP's. */ mainType?: string }
export interface CraftApp { id: string; label: string; alias: string; format: CraftFormat; files: readonly CraftFileKind[]
  /** The app marks an export, a print or a Save As with `saveAs`: a copy for the person, never a version of the document. */
  copies?: boolean
  /** Said when a save holds another kind of file: what happened and what to do. */
  refusedKind?: string
  /** What saving somebody's own file may lose. Asked before the first save over an uploaded file; not for `blank`, the empty file Crewship makes. */
  firstSave?: { description: string; lost: string; blank: string }
  /** The document can be presented as a slide show (`<app>:show-connect` in the editor bundle). */
  presents?: boolean }
const ascii = (s: string) => Uint8Array.from(s, c => c.charCodeAt(0))
export const CRAFT_APPS: readonly CraftApp[] = Object.freeze([
  { id: "wordcraft", label: "Word", alias: "word", format: "native", files: [] },
  { id: "gridcraft", label: "Sheet", alias: "sheet", format: "workbook", files: [] },
  { id: "pdfcraft", label: "PDF", alias: "pdf", format: "file", files: [{ extension: "pdf", mediaType: "application/pdf", magic: ascii("%PDF-") }], copies: true },
  { id: "cadcraft", label: "CAD", alias: "cad", format: "file", files: [{ extension: "dxf", mediaType: "image/vnd.dxf" }], copies: true },
  { id: "figcraft", label: "FigCraft", alias: "fig", format: "file", files: [{ extension: "figcraft", mediaType: "application/vnd.figcraft", magic: ascii("PK\x03\x04") }], copies: true },
  { id: "deckcraft", label: "Presentation", alias: "presentation", format: "file", files: [{ extension: "pptx", mediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation", magic: ascii("PK\x03\x04"), mainType: "application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml" }],
    copies: true, presents: true,
    refusedKind: "Not saved: this is not a PowerPoint (.pptx) file. Your changes are still open. Use File, Save As, PowerPoint Presentation to download them.",
    firstSave: {
      description: "DeckCraft writes the whole file again. It does not keep everything PowerPoint can put in a presentation.",
      lost: "Equations and some video and sound options can be lost, SmartArt can look different, and a chart you edit loses its Excel data.",
      blank: "sha256:dc68b13e34db19a592a7dff6b879c339fbbbe76e94faca54d16bb5e0ad3f1012",
    } },
])
export const CRAFT_APP_IDS: readonly string[] = CRAFT_APPS.map(a => a.id)
export const craftApp = (id: unknown): CraftApp | undefined => CRAFT_APPS.find(a => a.id === id)
export const isCraftApp = (id: unknown): id is string => craftApp(id) !== undefined
export const isCraftFileApp = (id: unknown): boolean => craftApp(id)?.format === "file"
export const CRAFT_FILE_APPS: readonly CraftApp[] = CRAFT_APPS.filter(a => a.format === "file")
const MAX_CONTENT_TYPES = 1 << 20
/** Whether an Office package's main part has this content type and carries no macros. Reads the ZIP
 * directory and [Content_Types].xml only; the server repeats the check with its own limits. */
function packageOf(bytes: Uint8Array, mainType: string): boolean {
  let macros = false
  try {
    const parts = unzipSync(bytes, { filter: f => {
      if (/(^|\/)vbaproject\.bin$/i.test(f.name)) macros = true
      return f.name === "[Content_Types].xml" && f.originalSize <= MAX_CONTENT_TYPES
    } })
    const types = parts["[Content_Types].xml"]
    if (!types || macros) return false
    const text = strFromU8(types).toLowerCase()
    return !text.includes("macroenabled") && (text.includes(`"${mainType}"`) || text.includes(`'${mainType}'`))
  } catch { return false }
}
/** The file kind of bytes for a file application: a magic prefix first, then a text kind (no NUL in
 * the first 64 KiB). Mirrors mooring.detectNativeFile. */
export function craftFileKind(app: CraftApp, bytes: Uint8Array): CraftFileKind | undefined {
  if (!bytes.length) return undefined
  const prefixed = app.files.find(k => k.magic && k.magic.length <= bytes.length && k.magic.every((b, i) => bytes[i] === b) && (!k.mainType || packageOf(bytes, k.mainType)))
  if (prefixed) return prefixed
  const head = bytes.subarray(0, 64 * 1024)
  return head.includes(0) ? undefined : app.files.find(k => !k.magic)
}
/** The file application that opens a file of this name, by extension. */
export const craftFileAppFor = (name: string): CraftApp | undefined => {
  const lower = name.toLowerCase()
  return CRAFT_FILE_APPS.find(a => a.files.some(k => lower.endsWith("." + k.extension)))
}
