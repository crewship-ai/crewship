import { strFromU8, Unzip, UnzipInflate, UnzipPassThrough } from "fflate"
import { GRIDCRAFT_MAX_FILE_BYTES } from "@/lib/mooring/gridcraft-draft-file"

import { XLSX_LIMITS } from "./xlsx-limits"
export { XLSX_LIMITS } from "./xlsx-limits"

const CRC_TABLE = Uint32Array.from({ length: 256 }, (_, index) => {
  let value = index
  for (let bit = 0; bit < 8; bit++) value = value & 1 ? 0xedb88320 ^ value >>> 1 : value >>> 1
  return value >>> 0
})
function updateCrc(crc: number, bytes: Uint8Array): number {
  for (const value of bytes) crc = crc >>> 8 ^ CRC_TABLE[(crc ^ value) & 255]
  return crc
}

/** Something the preview could not read: it stops there, and shows the rest. */
export function workbookRefusal(reason: string): Error {
  return new Error(`${reason} Download the original workbook.`)
}

/** What the preview must not read at all (encrypted, macros, external content, a broken ZIP, DTDs): the whole preview refuses. */
export class WorkbookSecurityError extends Error {
  constructor(message: string) { super(message); this.name = "WorkbookSecurityError" }
}
export const workbookSecurity = (reason: string) => new WorkbookSecurityError(`${reason} Download the original workbook.`)

/** The parts the preview reads; drawings, pivot caches, comments and the rest are never inflated. */
export const readsPart = (name: string) => name === "[Content_Types].xml" || name.endsWith(".rels") || /^xl\/(workbook|sharedStrings|styles)\.xml$/.test(name) || /^xl\/worksheets\/[^/]+\.xml$/.test(name)

export interface UnpackedWorkbook extends Map<string, Uint8Array> {
  /** Parts cut where the reading budget ran out: what they hold is the start of the part. */
  cut?: Set<string>
}

/** No ZIP size declaration is trusted as an allocation/expansion budget. */
export function unpackBoundedWorkbook(bytes: Uint8Array, expandedLimit = XLSX_LIMITS.expandedBytes): UnpackedWorkbook {
  return unpack(bytes, expandedLimit)
}

/** The editor already has this file. Only Compare may scan a larger input,
 * with unchanged entry, expansion, part and integrity checks. */
export function unpackConflictWorkbook(bytes: Uint8Array, parts: ReadonlySet<string>, expandedLimit: number): UnpackedWorkbook {
  return unpack(bytes, expandedLimit, parts)
}

// fflate queues compressed chunks until start(). Drain skipped media without
// retaining a view per chunk or ever passing those bytes to the inflater.
class SkipStored extends UnzipPassThrough { override push() {} }
class SkipDeflated extends SkipStored { static override compression = 8 }

function unpack(bytes: Uint8Array, expandedLimit: number, parts?: ReadonlySet<string>): UnpackedWorkbook {
  const inputLimit = parts ? GRIDCRAFT_MAX_FILE_BYTES : XLSX_LIMITS.compressedBytes
  if (bytes.byteLength > inputLimit) throw workbookSecurity(`Workbook exceeds the ${inputLimit / 1024 / 1024} MiB input limit.`)
  if (bytes[0] === 0xd0 && bytes[1] === 0xcf) throw workbookSecurity("Encrypted or legacy workbooks cannot be previewed.")
  if (bytes.length < 22 || bytes[0] !== 0x50 || bytes[1] !== 0x4b || bytes[2] !== 3 || bytes[3] !== 4) throw workbookSecurity("Workbook is not a supported XLSX ZIP archive.")
  // Require a complete single-disk archive. ZIP64 is outside this bounded view.
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  let end = -1
  for (let at = bytes.length - 22; at >= Math.max(0, bytes.length - 65_557); at--) {
    if (view.getUint32(at, true) === 0x06054b50 && at + 22 + view.getUint16(at + 20, true) === bytes.length) { end = at; break }
  }
  if (end < 0 || view.getUint16(end + 4, true) || view.getUint16(end + 6, true)) throw workbookSecurity("Workbook ZIP is incomplete or unsupported.")
  const declaredEntries = view.getUint16(end + 10, true)
  if (!declaredEntries || declaredEntries > XLSX_LIMITS.entries || view.getUint16(end + 8, true) !== declaredEntries || view.getUint32(end + 16, true) + view.getUint32(end + 12, true) !== end) throw workbookSecurity("Workbook ZIP exceeds the entry limit or is unsupported.")
  const checksums = new Map<string, number>()
  let directory = view.getUint32(end + 16, true)
  for (let index = 0; index < declaredEntries; index++) {
    if (directory + 46 > end || view.getUint32(directory, true) !== 0x02014b50) throw workbookSecurity("Workbook ZIP directory is corrupt.")
    const nameLength = view.getUint16(directory + 28, true)
    const next = directory + 46 + nameLength + view.getUint16(directory + 30, true) + view.getUint16(directory + 32, true)
    const local = view.getUint32(directory + 42, true)
    if (next > end || local + 30 > directory || view.getUint32(local, true) !== 0x04034b50 || view.getUint16(local + 26, true) !== nameLength) throw workbookSecurity("Workbook ZIP directory is corrupt or unsupported.")
    if (view.getUint16(directory + 8, true) & 0x41 || view.getUint16(local + 6, true) & 0x41) throw workbookSecurity("Encrypted workbooks cannot be previewed.")
    if (local + 30 + nameLength > directory || !bytes.subarray(directory + 46, directory + 46 + nameLength).every((value, offset) => bytes[local + 30 + offset] === value)) throw workbookSecurity("Workbook ZIP entry names disagree.")
    const name = strFromU8(bytes.subarray(local + 30, local + 30 + nameLength), !(view.getUint16(local + 6, true) & 2048))
    checksums.set(name, view.getUint32(directory + 16, true))
    directory = next
  }
  if (directory !== end) throw workbookSecurity("Workbook ZIP directory is corrupt.")
  let entries = 0, started = 0, completed = 0, expanded = 0
  let failure: Error | null = null
  const seen = new Set<string>(), files: UnpackedWorkbook = new Map<string, Uint8Array>()
  files.cut = new Set()
  const limit = Math.min(expandedLimit, XLSX_LIMITS.expandedBytes)
  const unzip = new Unzip(file => {
    if (++entries > XLSX_LIMITS.entries || seen.has(file.name)) throw workbookSecurity("Workbook ZIP contains too many or duplicate entries.")
    seen.add(file.name)
    if (file.name.length > 512 || file.name.startsWith("/") || /[\\\0]/.test(file.name) || file.name.replace(/\/$/, "").split("/").some(part => !part || part === "." || part === "..")) throw workbookSecurity("Workbook ZIP contains an unsafe path.")
    if (/vbaProject|macrosheets|externalLinks/i.test(file.name)) throw workbookSecurity("Macros and external workbook links are not supported.")
    if (file.compression !== 0 && file.compression !== 8) throw workbookSecurity("Workbook uses unsupported ZIP compression.")
    // Parts the preview never reads are skipped, not inflated.
    if (!readsPart(file.name) || parts && !parts.has(file.name)) {
      if (parts) {
        file.ondata = () => {}
        unzip.register(file.compression === 0 ? SkipStored : SkipDeflated)
        try { file.start() } finally { unzip.register(file.compression === 0 ? UnzipPassThrough : UnzipInflate) }
      }
      return
    }
    started++
    const chunks: Uint8Array[] = []
    let size = 0, crc = -1, done = false
    const keep = (cut: boolean) => {
      const content = new Uint8Array(size)
      let offset = 0
      for (const part of chunks) { content.set(part, offset); offset += part.byteLength }
      files.set(file.name, content)
      if (cut) files.cut!.add(file.name)
      done = true; completed++
    }
    file.ondata = (error, chunk, final) => {
      if (failure || done) return
      if (error) { failure = workbookSecurity("Workbook ZIP is encrypted, corrupt or unsupported."); return }
      // A reading budget: past it the part is cut where it is, and the inflater stops.
      const room = Math.min(XLSX_LIMITS.partBytes - size, limit - expanded)
      if (chunk.byteLength > room) {
        // Every selected part must be complete for Compare. Stop the ZIP
        // stream now instead of inflating the rest of an unusable entry.
        if (parts) { failure = workbookRefusal("A workbook part is too large to compare here."); return }
        const part = chunk.subarray(0, Math.max(0, room))
        chunks.push(part); size += part.byteLength; expanded += part.byteLength
        keep(true)
        file.terminate()
        return
      }
      expanded += chunk.byteLength; size += chunk.byteLength
      crc = updateCrc(crc, chunk)
      chunks.push(chunk)
      if (final) {
        if (((crc ^ -1) >>> 0) !== checksums.get(file.name)) { failure = workbookSecurity("Workbook ZIP checksum is corrupt."); return }
        if (file.originalSize !== undefined && file.originalSize !== size) { failure = workbookSecurity("Workbook ZIP entry size is corrupt."); return }
        keep(false)
      }
    }
    file.start()
  })
  // Synchronous streaming inflate, not whole-entry unzip or nested workers.
  // Small compressed pushes bound the temporary output of one decoder call;
  // stop feeding immediately when actual emitted bytes exceed the budget.
  unzip.register(UnzipInflate)
  for (let at = 0; at < bytes.length; at += 256) {
    unzip.push(bytes.subarray(at, at + 256), at + 256 >= bytes.length)
    if (failure) throw failure
  }
  if (entries !== declaredEntries || completed !== started) throw workbookSecurity("Workbook ZIP is incomplete or corrupt.")
  return files
}
