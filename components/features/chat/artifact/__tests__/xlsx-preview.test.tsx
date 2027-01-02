import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { zipSync, strToU8 } from "fflate"
import { XlsxPreview, workbookWindowNote } from "../xlsx-preview"
import { parseXlsxWorkbook, type WorkbookData } from "../xlsx-data"
import type { TableRow } from "../table-data"

vi.mock("react-virtuoso", () => ({ TableVirtuoso: ({ data, fixedHeaderContent, itemContent }: { data: TableRow[]; fixedHeaderContent: () => React.ReactNode; itemContent: (index: number, row: TableRow) => React.ReactNode }) => <table><thead>{fixedHeaderContent()}</thead><tbody>{data.map((row, index) => <tr key={row.index}>{itemContent(index, row)}</tr>)}</tbody></table> }))
const workbook: WorkbookData = { formulas: 2, missingFormulaResults: 1, sheets: [
  { name: "Revenue", table: { columns: 2, rows: [["Alpha", "10"], ["Beta", "2"]] } },
  { name: "Costs", table: { columns: 1, rows: [["Saved cost"]] } },
] }
const workers: TestWorker[] = []
class TestWorker {
  onmessage: ((event: MessageEvent) => void) | null = null
  onerror: (() => void) | null = null
  terminate = vi.fn()
  postMessage = vi.fn()
  constructor(public url: string) { workers.push(this) }
  deliver(data = workbook) { this.onmessage?.({ data: { workbook: data } } as MessageEvent) }
}
beforeEach(() => { workers.length = 0; vi.stubGlobal("Worker", TestWorker); vi.stubGlobal("crypto", { subtle: { digest: vi.fn().mockResolvedValue(new Uint8Array(32).buffer) } }) })
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers() })

describe("XLSX worker preview", () => {
  it("uses local worker, saved values and source sheet/coordinates only on explicit selection", async () => {
    const ask = vi.fn(), source = new Uint8Array([1, 2, 3])
    render(<XlsxPreview path="reports/budget.xlsx" bytes={source} onAskSelection={ask} />)
    expect(workers[0].url).toBe("/chat-workers/xlsx-v1.js")
    expect(workers[0].postMessage).toHaveBeenCalledWith({ bytes: expect.any(ArrayBuffer) }, [expect.any(ArrayBuffer)])
    await act(async () => workers[0].deliver())
    expect(screen.getByText(/Saved values only/)).toHaveTextContent("1 formula results were not saved")
    expect(ask).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Sort column B" }))
    fireEvent.change(screen.getByLabelText("Filter table"), { target: { value: "Beta" } })
    fireEvent.click(screen.getByLabelText("Select source row 2"))
    fireEvent.click(screen.getByRole("button", { name: "Ask about selection (1)" }))
    expect(ask.mock.calls[0][0]).toContain('"sheet": "Revenue"')
    expect(ask.mock.calls[0][0]).toContain('"range": "A2:B2"')
    expect(ask.mock.calls[0][0]).toContain('"sha256": "' + "0".repeat(64) + '"')
    fireEvent.change(screen.getByLabelText("Worksheet"), { target: { value: "1" } })
    expect(screen.getByText("Saved cost")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Ask about selection (0)" })).toBeDisabled()
  })
  it("hides old values and selection immediately when source/path changes, ignores stale workers", async () => {
    const source = new Uint8Array([1]), next = new Uint8Array([2]), ask = vi.fn()
    const view = render(<XlsxPreview path="a.xlsx" bytes={source} onAskSelection={ask} />)
    await act(async () => workers[0].deliver())
    fireEvent.click(screen.getByLabelText("Select source row 1"))
    view.rerender(<XlsxPreview path="b.xlsx" bytes={next} onAskSelection={ask} />)
    expect(screen.queryByText("Alpha")).not.toBeInTheDocument()
    expect(workers[0].terminate).toHaveBeenCalled()
    await act(async () => workers[0].deliver())
    expect(screen.queryByText("Alpha")).not.toBeInTheDocument()
    await act(async () => workers[1].deliver())
    expect(screen.getByRole("button", { name: "Ask about selection (0)" })).toBeDisabled()
  })
  it("on timeout shows the sheets read so far, and the file with Download when none arrived", async () => {
    vi.useFakeTimers()
    const view = render(<XlsxPreview path="a.xlsx" bytes={new Uint8Array([1])} />)
    // The first sheet arrives and shows at once; the second never does.
    await act(async () => { await workers[0].onmessage?.({ data: { progress: { index: 0, names: ["Revenue", "Costs"], sheet: workbook.sheets[0] } } } as MessageEvent) })
    expect(screen.getByText("Alpha")).toBeInTheDocument()
    await act(async () => { vi.advanceTimersByTime(15_001) })
    expect(screen.getByText("Alpha")).toBeInTheDocument()
    expect(workers[0].terminate).toHaveBeenCalled()
    fireEvent.change(screen.getByLabelText("Worksheet"), { target: { value: "1" } })
    expect(screen.getByTestId("xlsx-sheet-not-shown")).toHaveTextContent("Not read in time")
    // A late final answer from the terminated worker changes nothing.
    await act(async () => workers[0].deliver())
    expect(screen.getByTestId("xlsx-sheet-not-shown")).toBeInTheDocument()
    view.unmount()
    render(<XlsxPreview path="slow.xlsx" bytes={new Uint8Array([1, 2])} />)
    act(() => vi.advanceTimersByTime(15_001))
    expect(screen.getByRole("alert")).toHaveTextContent("took too long")
    expect(screen.getByText("slow.xlsx")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Download" })).toBeInTheDocument()
  })
  it("marks a sheet that couldn't be shown and opens on the first one that can", async () => {
    render(<XlsxPreview path="a.xlsx" bytes={new Uint8Array([1])} />)
    await act(async () => workers[0].deliver({ formulas: 0, missingFormulaResults: 0, sheets: [
      { name: "Broken", table: { rows: [], columns: 0 }, error: "Couldn’t be shown — download to see it." },
      { name: "Good", table: { rows: [["ok"]], columns: 1 } },
    ] }))
    expect(screen.getByText("ok")).toBeInTheDocument()
    expect(screen.getByRole("option", { name: "Broken (not shown)" })).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText("Worksheet"), { target: { value: "0" } })
    expect(screen.getByTestId("xlsx-sheet-not-shown")).toHaveTextContent("Couldn’t be shown — download to see it.")
    expect(screen.getByRole("button", { name: "Download" })).toBeInTheDocument()
  })
  it("says a sheet was read only in part", () => {
    expect(workbookWindowNote({ rows: [["a"], ["b"]], columns: 1 }, { rows: 2, columns: 1 }, true)).toBe("Showing rows 1–2 of 2+ · columns A–A of 1. Download for the full workbook.")
    expect(workbookWindowNote({ rows: [["a"]], columns: 1 }, { rows: 1, columns: 1 })).toBeNull()
  })
  it("offers fallback on parse error and disables selection context without SHA", async () => {
    const view = render(<XlsxPreview path="a.xlsx" bytes={new Uint8Array([1])} />)
    await act(async () => workers[0].onmessage?.({ data: { error: "Encrypted workbook. Download the original workbook." } } as MessageEvent))
    expect(screen.getByRole("alert")).toHaveTextContent("Download")
    view.unmount()
    vi.stubGlobal("crypto", { subtle: { digest: vi.fn().mockRejectedValue(new Error("unavailable")) } })
    render(<XlsxPreview path="a.xlsx" bytes={new Uint8Array([1])} onAskSelection={vi.fn()} />)
    await act(async () => workers[1].deliver())
    fireEvent.click(screen.getByLabelText("Select source row 1"))
    expect(screen.getByRole("button", { name: "Ask about selection (1)" })).toBeDisabled()
  })
  it("shows the first rows and columns of a large workbook with a quiet note, and none for one that fits", async () => {
    const NS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main", REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
    const rows = Array.from({ length: 620 }, (_, r) => `<row r="${r + 1}">${Array.from({ length: 60 }, () => `<c><v>${r}</v></c>`).join("")}</row>`).join("")
    const bytes = zipSync({
      "[Content_Types].xml": strToU8("<Types/>"),
      "xl/workbook.xml": strToU8(`<workbook xmlns="${NS}" xmlns:r="${REL}"><sheets><sheet name="Strats" sheetId="1" r:id="r0"/><sheet name="Small" sheetId="2" r:id="r1"/></sheets></workbook>`),
      "xl/_rels/workbook.xml.rels": strToU8(`<Relationships><Relationship Id="r0" Type="${REL}/worksheet" Target="worksheets/sheet0.xml"/><Relationship Id="r1" Type="${REL}/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`),
      "xl/worksheets/sheet0.xml": strToU8(`<worksheet xmlns="${NS}"><dimension ref="A1:XFD1048576"/><sheetData>${rows}<row r="1048576"><c r="XFD1048576"/></row></sheetData></worksheet>`),
      "xl/worksheets/sheet1.xml": strToU8(`<worksheet xmlns="${NS}"><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`),
    })
    const parsed = await parseXlsxWorkbook(bytes)
    render(<XlsxPreview path="Agent_1_strats.xlsx" bytes={new Uint8Array([1])} />)
    await act(async () => workers[0].deliver(parsed))
    expect(screen.getByTestId("xlsx-window-note")).toHaveTextContent("Showing rows 1–500 of 620 · columns A–AX of 60. Download for the full workbook.")
    expect(screen.getAllByLabelText(/^Select source row \d+$/)).toHaveLength(500)
    fireEvent.change(screen.getByLabelText("Worksheet"), { target: { value: "1" } })
    expect(screen.queryByTestId("xlsx-window-note")).toBeNull()
    expect(workbookWindowNote({ rows: [["a"]], columns: 1 }, undefined)).toBeNull()
  })
})
