"use client"

import { useEffect, useState, type ReactNode } from "react"
import { Download } from "lucide-react"
import { TableGrid } from "./table-preview"
import { columnLabel } from "./table-data"
import { SHEET_NOT_SHOWN, XLSX_LIMITS } from "./xlsx-limits"
import type { WorkbookData, WorkbookSheet } from "./xlsx-data"

export const XLSX_PREVIEW_TIMEOUT_MS = 15_000
const NOT_READ_IN_TIME = "Not read in time — download to see it."
const READING = "Reading…"

/**
 * "Showing rows 1–500 of 2,140 · columns A–AX of 64. Download for the full
 * workbook." when the sheet is larger than what is shown; "of 300+" when the
 * reading stopped before the sheet's end was known.
 */
export function workbookWindowNote(table: { rows: string[][]; columns: number }, extent?: { rows: number; columns: number }, partial = false): string | null {
  const rows = table.rows.length, columns = table.columns
  const total = { rows: Math.max(extent?.rows ?? 0, rows), columns: Math.max(extent?.columns ?? 0, columns) }
  if (!partial && total.rows <= rows && total.columns <= columns) return null
  const n = (value: number) => value.toLocaleString("en-US")
  const more = partial && total.rows <= rows ? "+" : ""
  return `Showing rows 1–${n(rows)} of ${n(total.rows)}${more} · columns A–${columnLabel(Math.max(columns, 1) - 1)} of ${n(total.columns)}. Download for the full workbook.`
}

const formatSize = (bytes: number) => bytes >= 1024 * 1024 ? `${(bytes / 1024 / 1024).toFixed(1)} MB` : `${Math.max(1, Math.round(bytes / 1024))} KB`
function downloadBytes(bytes: Uint8Array, name: string) {
  const url = URL.createObjectURL(new Blob([new Uint8Array(bytes)], { type: "application/octet-stream" }))
  const link = document.createElement("a")
  link.href = url; link.download = name; link.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

type Result = { source: Uint8Array; path: string; workbook?: WorkbookData; version?: string; error?: string; final?: boolean }

/**
 * The workbook, read locally in a worker. It always opens: a sheet past a
 * reading limit shows what was read with a note, a sheet that can't be read is
 * marked while the others show, and a slow workbook shows the sheets read in
 * time. Only a file that must not be read at all (encrypted, macros, external
 * content, a broken archive) shows a refusal, with the file and Download.
 */
export function XlsxPreview({ bytes, path, onAskSelection, offer }: { bytes: Uint8Array<ArrayBuffer>; path: string; onAskSelection?: (context: string) => void; /** Shown beside a refusal: the workbook as a Sheet instead. */ offer?: ReactNode }) {
  const [result, setResult] = useState<Result | null>(null)
  const [selectedSheet, setSelectedSheet] = useState<{ source: Uint8Array; path: string; index: number } | null>(null)
  useEffect(() => {
    if (bytes.byteLength > XLSX_LIMITS.compressedBytes) { setResult({ source: bytes, path, error: `This workbook is larger than the ${XLSX_LIMITS.compressedBytes / 1024 / 1024} MB the preview reads.`, final: true }); return }
    let worker: Worker
    try { worker = new Worker("/chat-workers/xlsx-v1.js", { type: "module" }) }
    catch { setResult({ source: bytes, path, error: "Workbook worker is unavailable. Download the original workbook.", final: true }); return }
    // `mounted`: results may still be shown; `listening`: the worker's messages still count.
    let mounted = true, listening = true
    // Sheets as they arrive, by index; the rest of the names are listed and marked when time runs out.
    const arrived: WorkbookSheet[] = []
    let names: string[] = []
    const finish = () => { listening = false; clearTimeout(timer); worker.terminate() }
    const show = async (workbook: WorkbookData) => {
      try {
        const digest = await crypto.subtle.digest("SHA-256", bytes)
        const version = Array.from(new Uint8Array(digest), value => value.toString(16).padStart(2, "0")).join("")
        if (mounted) setResult({ source: bytes, path, workbook, version, final: true })
      } catch { if (mounted) setResult({ source: bytes, path, workbook, final: true }) }
    }
    const sofar = (missing: string): WorkbookData => ({ formulas: 0, missingFormulaResults: 0, sheets: names.map((name, index) => arrived[index] ?? { name, table: { rows: [], columns: 0 }, error: missing }) })
    const refuse = (error: string) => { if (mounted) setResult({ source: bytes, path, error, final: true }) }
    // A few MB of workbook is parsed off the main thread; when it runs out of time, what arrived is shown.
    const timer = setTimeout(() => {
      if (!listening) return
      finish()
      if (arrived.some(Boolean)) void show(sofar(NOT_READ_IN_TIME))
      else refuse("This workbook took too long to read here.")
    }, XLSX_PREVIEW_TIMEOUT_MS)
    worker.onerror = () => {
      if (!listening) return
      finish()
      if (arrived.some(Boolean)) void show(sofar(SHEET_NOT_SHOWN))
      else refuse("Could not parse workbook. Download the original workbook.")
    }
    worker.onmessage = async ({ data }: MessageEvent<{ workbook?: WorkbookData; error?: string; progress?: { sheet: WorkbookSheet; index: number; names: string[] } }>) => {
      if (!listening) return
      if (data.progress) {
        arrived[data.progress.index] = data.progress.sheet; names = data.progress.names
        // The first sheet shows as soon as it is read; the others are listed as still to come.
        if (mounted) setResult({ source: bytes, path, workbook: sofar(READING) })
        return
      }
      finish()
      if (data.error || !data.workbook?.sheets.length) { refuse(data.error ?? "Workbook has no supported worksheets. Download the original workbook."); return }
      await show(data.workbook)
    }
    const copy = bytes.slice().buffer
    worker.postMessage({ bytes: copy }, [copy])
    return () => { mounted = false; finish() }
  }, [bytes, path])
  const current = result?.source === bytes && result.path === path ? result : null
  const name = path.split("/").pop() || path
  if (current?.error) return <div className="space-y-2 p-4 text-sm">
    <p className="font-medium" title={name}>{name} <span className="font-normal text-muted-foreground">· {formatSize(bytes.byteLength)}</span></p>
    <p role="alert" className="text-muted-foreground">{current.error}</p>
    <button type="button" onClick={() => downloadBytes(bytes, name)} className="inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs hover:bg-accent coarse:min-h-[44px]"><Download className="size-3.5" aria-hidden />Download</button>
    {offer}
  </div>
  if (!current?.workbook) return <p role="status" className="p-4 text-sm text-muted-foreground">Preparing workbook…</p>
  const sheets = current.workbook.sheets
  const firstShown = Math.max(0, sheets.findIndex(item => !item.error))
  const index = selectedSheet?.source === bytes && selectedSheet.path === path && sheets[selectedSheet.index] ? selectedSheet.index : firstShown
  const sheet = sheets[index]
  const note = sheet.error ? null : workbookWindowNote(sheet.table, sheet.extent, sheet.partial)
  return <section aria-label="Workbook preview" className="flex h-full min-h-0 flex-col">
    <div className="flex flex-wrap items-center gap-2 border-b p-2 text-xs">
      <label>Worksheet <select aria-label="Worksheet" className="rounded border bg-background p-2 coarse:min-h-[44px]" value={index} onChange={event => setSelectedSheet({ source: bytes, path, index: Number(event.target.value) })}>{sheets.map((item, number) => <option key={`${number}:${item.name}`} value={number}>{item.error && item.error !== READING ? `${item.name} (not shown)` : item.name}</option>)}</select></label>
      <span>Saved values only; formulas are never calculated. {current.workbook.missingFormulaResults > 0 && `${current.workbook.missingFormulaResults} formula results were not saved.`}</span>
      {note && <span data-testid="xlsx-window-note" className="text-muted-foreground">{note}</span>}
    </div>
    {sheet.error
      ? <div data-testid="xlsx-sheet-not-shown" className="space-y-2 p-4 text-sm text-muted-foreground">
          <p role={sheet.error === READING ? "status" : undefined}>{sheet.error}</p>
          {sheet.error !== READING && <button type="button" onClick={() => downloadBytes(bytes, name)} className="inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs text-foreground hover:bg-accent coarse:min-h-[44px]"><Download className="size-3.5" aria-hidden />Download</button>}
        </div>
      : <TableGrid key={`${index}:${sheet.name}`} bytes={bytes} path={path} table={sheet.table} version={current.version} sheet={sheet.name} onAskSelection={onAskSelection} />}
  </section>
}
