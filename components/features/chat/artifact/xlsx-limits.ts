/**
 * Where the local workbook preview stops reading. None of these refuses the
 * preview: past one the preview shows what it read and says so. Only what is
 * unsafe to read refuses (xlsx-archive.ts WorkbookSecurityError).
 */
export const XLSX_LIMITS = {
  compressedBytes: 64 * 1024 * 1024,
  /** Workbook parts read in all; past it a part is cut where it is and later ones are not read. */
  expandedBytes: 96 * 1024 * 1024,
  /** One part; past it the part is cut where it is (a sheet's window is near its start). */
  partBytes: 16 * 1024 * 1024,
  entries: 4096,
  sheets: 10,
  /** Any coordinate a workbook may hold. */
  rows: 1_048_576,
  columns: 16_384,
  /** What the preview shows of each sheet: rows past it are never parsed into cells. */
  windowRows: 500,
  windowColumns: 50,
  /** Cells shown in all; past it the preview stops reading. */
  cells: 200_000,
  /** One cell's text; longer text is cut. */
  cellCharacters: 32_768,
  projectedTextBytes: 10 * 1024 * 1024,
  /** XML nodes per part read. */
  xmlNodes: 1_000_000,
  xmlDepth: 64,
  /** The worker stops reading after this and returns what it has. */
  readingMs: 11_000,
} as const

/** A sheet nothing of which could be shown; the other sheets still show. */
export const SHEET_NOT_SHOWN = "Couldn’t be shown — download to see it."
