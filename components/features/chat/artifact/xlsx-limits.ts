export const XLSX_LIMITS = {
  compressedBytes: 5 * 1024 * 1024,
  expandedBytes: 20 * 1024 * 1024,
  entries: 128,
  sheets: 10,
  /** Any coordinate a workbook may hold; past these a cell is refused. */
  rows: 1_048_576,
  columns: 16_384,
  /** What the preview shows of each sheet: cells past it are read, counted and left out. */
  windowRows: 500,
  windowColumns: 50,
  cells: 200_000,
  cellCharacters: 32_768,
  projectedTextBytes: 10 * 1024 * 1024,
  xmlNodes: 1_000_000,
  xmlDepth: 64,
} as const
