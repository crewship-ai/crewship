"use client"

import { useEffect, useState, type ReactNode } from "react"
import { TableGrid } from "./table-preview"
import { columnLabel } from "./table-data"
import { XLSX_LIMITS } from "./xlsx-limits"
import type { WorkbookData } from "./xlsx-data"

export const XLSX_PREVIEW_TIMEOUT_MS = 15_000

/** "Showing rows 1–500 of 2,140 · columns A–AX of 64. Download for the full workbook." when the sheet is larger than the window. */
export function workbookWindowNote(table: { rows: string[][]; columns: number }, extent?: { rows: number; columns: number }): string | null {
  if (!extent) return null
  const rows = table.rows.length, columns = table.columns
  if (extent.rows <= rows && extent.columns <= columns) return null
  const n = (value: number) => value.toLocaleString("en-US")
  return `Showing rows 1–${n(rows)} of ${n(extent.rows)} · columns A–${columnLabel(Math.max(columns, 1) - 1)} of ${n(extent.columns)}. Download for the full workbook.`
}

export function XlsxPreview({ bytes, path, onAskSelection, offer }: { bytes: Uint8Array<ArrayBuffer>; path: string; onAskSelection?: (context: string) => void; /** Shown beside a refusal: the workbook as a Sheet instead. */ offer?: ReactNode }) {
  const [result, setResult] = useState<{ source: Uint8Array; path: string; workbook?: WorkbookData; version?: string; error?: string } | null>(null)
  const [selectedSheet, setSelectedSheet] = useState<{ source: Uint8Array; path: string; index: number } | null>(null)
  useEffect(() => {
    if (bytes.byteLength > XLSX_LIMITS.compressedBytes) { setResult({ source: bytes, path, error: "Workbook exceeds the 5 MiB input limit. Download the original workbook." }); return }
    let worker: Worker
    try { worker = new Worker("/chat-workers/xlsx-v1.js", { type: "module" }) }
    catch { setResult({ source: bytes, path, error: "Workbook worker is unavailable. Download the original workbook." }); return }
    let active = true
    const finish = () => { clearTimeout(timer); worker.terminate() }
    // A few MB of workbook is parsed off the main thread; give it time before calling it a failure.
    const timer = setTimeout(() => { finish(); if (active) setResult({ source: bytes, path, error: "Workbook preview timed out. Download the original workbook." }); active = false }, XLSX_PREVIEW_TIMEOUT_MS)
    worker.onerror = () => { finish(); if (active) setResult({ source: bytes, path, error: "Could not parse workbook. Download the original workbook." }); active = false }
    worker.onmessage = async ({ data }: MessageEvent<{ workbook?: WorkbookData; error?: string }>) => {
      finish()
      if (!active) return
      if (data.error || !data.workbook?.sheets.length) { setResult({ source: bytes, path, error: data.error ?? "Workbook has no supported worksheets. Download the original workbook." }); active = false; return }
      try {
        const digest = await crypto.subtle.digest("SHA-256", bytes)
        const version = Array.from(new Uint8Array(digest), value => value.toString(16).padStart(2, "0")).join("")
        if (active) setResult({ source: bytes, path, workbook: data.workbook, version })
      } catch { if (active) setResult({ source: bytes, path, workbook: data.workbook }) }
    }
    const copy = bytes.slice().buffer
    worker.postMessage({ bytes: copy }, [copy])
    return () => { active = false; finish() }
  }, [bytes, path])
  const current = result?.source === bytes && result.path === path ? result : null
  if (current?.error) return <div className="space-y-2 p-4 text-sm"><p role="alert" className="text-muted-foreground">{current.error}</p>{offer}</div>
  if (!current?.workbook) return <p role="status" className="p-4 text-sm text-muted-foreground">Preparing workbook…</p>
  const index = selectedSheet?.source === bytes && selectedSheet.path === path ? selectedSheet.index : 0
  const sheet = current.workbook.sheets[index]
  const note = workbookWindowNote(sheet.table, sheet.extent)
  return <section aria-label="Workbook preview" className="flex h-full min-h-0 flex-col">
    <div className="flex flex-wrap items-center gap-2 border-b p-2 text-xs">
      <label>Worksheet <select aria-label="Worksheet" className="rounded border bg-background p-2 coarse:min-h-[44px]" value={index} onChange={event => setSelectedSheet({ source: bytes, path, index: Number(event.target.value) })}>{current.workbook.sheets.map((item, number) => <option key={item.name} value={number}>{item.name}</option>)}</select></label>
      <span>Saved values only; formulas are never calculated. {current.workbook.missingFormulaResults > 0 && `${current.workbook.missingFormulaResults} formula results were not saved.`}</span>
      {note && <span data-testid="xlsx-window-note" className="text-muted-foreground">{note}</span>}
    </div>
    <TableGrid key={sheet.name} bytes={bytes} path={path} table={sheet.table} version={current.version} sheet={sheet.name} onAskSelection={onAskSelection} />
  </section>
}
