import { parseXlsxWorkbook } from "./xlsx-data"
import { XLSX_LIMITS } from "./xlsx-limits"

// Each sheet is posted as soon as it is read, and the reading stops at its own
// deadline with what it has, so a slow workbook still shows its first sheets.
self.onmessage = async ({ data }: MessageEvent<{ bytes: ArrayBuffer }>) => {
  try {
    const workbook = await parseXlsxWorkbook(new Uint8Array(data.bytes), {
      deadline: Date.now() + XLSX_LIMITS.readingMs,
      onSheet: (sheet, index, names) => self.postMessage({ progress: { sheet, index, names } }),
    })
    self.postMessage({ workbook })
  } catch (error) { self.postMessage({ error: error instanceof Error ? error.message : "Could not parse workbook. Download the original workbook." }) }
}
