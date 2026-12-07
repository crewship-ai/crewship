/** The bundled Craft applications, mirroring internal/craftapps/registry.go. Word and Sheet have
 * their own hosts; a file application (PDF, CAD, FigCraft) keeps its own native file as each
 * version and is hosted by the generic file editor host over the craft-web-host contract. */
export type CraftFormat = "native" | "workbook" | "file"
export interface CraftFileKind { extension: string; mediaType: string; magic?: Uint8Array }
export interface CraftApp { id: string; label: string; alias: string; format: CraftFormat; files: readonly CraftFileKind[] }
const ascii = (s: string) => Uint8Array.from(s, c => c.charCodeAt(0))
export const CRAFT_APPS: readonly CraftApp[] = Object.freeze([
  { id: "wordcraft", label: "Word", alias: "word", format: "native", files: [] },
  { id: "gridcraft", label: "Sheet", alias: "sheet", format: "workbook", files: [] },
  { id: "pdfcraft", label: "PDF", alias: "pdf", format: "file", files: [{ extension: "pdf", mediaType: "application/pdf", magic: ascii("%PDF-") }] },
  { id: "cadcraft", label: "CAD", alias: "cad", format: "file", files: [{ extension: "dxf", mediaType: "image/vnd.dxf" }] },
  { id: "figcraft", label: "FigCraft", alias: "fig", format: "file", files: [{ extension: "figcraft", mediaType: "application/vnd.figcraft", magic: ascii("PK\x03\x04") }] },
])
export const CRAFT_APP_IDS: readonly string[] = CRAFT_APPS.map(a => a.id)
export const craftApp = (id: unknown): CraftApp | undefined => CRAFT_APPS.find(a => a.id === id)
export const isCraftApp = (id: unknown): id is string => craftApp(id) !== undefined
export const isCraftFileApp = (id: unknown): boolean => craftApp(id)?.format === "file"
export const CRAFT_FILE_APPS: readonly CraftApp[] = CRAFT_APPS.filter(a => a.format === "file")
/** The file kind of bytes for a file application: a magic prefix first, then a text kind (no NUL in
 * the first 64 KiB). Mirrors mooring.detectNativeFile. */
export function craftFileKind(app: CraftApp, bytes: Uint8Array): CraftFileKind | undefined {
  if (!bytes.length) return undefined
  const prefixed = app.files.find(k => k.magic && k.magic.length <= bytes.length && k.magic.every((b, i) => bytes[i] === b))
  if (prefixed) return prefixed
  const head = bytes.subarray(0, 64 * 1024)
  return head.includes(0) ? undefined : app.files.find(k => !k.magic)
}
/** The file application that opens a file of this name, by extension. */
export const craftFileAppFor = (name: string): CraftApp | undefined => {
  const lower = name.toLowerCase()
  return CRAFT_FILE_APPS.find(a => a.files.some(k => lower.endsWith("." + k.extension)))
}
