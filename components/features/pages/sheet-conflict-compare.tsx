"use client"

import * as React from "react"
import { Button } from "@/components/ui/button"
import { cellKey, restorable, sameContent, unread, UNKNOWN, type ConflictChoice, type ConflictRow, type ConflictValue } from "./sheet-conflict-cells"

/** What Compare shows: the cells read in this page, or why they could not be. */
export type ConflictComparison = { rows: ConflictRow[] } | { error: string }

/**
 * The agent changed cells the person also changed (A2). One sentence and Compare, never "Saved": the person's
 * values are kept in this browser. Compare shows each cell with the value before, the person's and the agent's,
 * and lets them keep theirs per cell or for all, or decide later (the copy stays, also after a reload).
 */
export function SheetConflictNotice({ agentName, cells, onCompare, onDownload }: { agentName: string; cells: string; onCompare(): void; onDownload(): void }) {
  return <div role="alert" data-testid="sheet-agent-conflict" className="flex flex-wrap items-center gap-2 px-2 py-1.5">
    <span className="min-w-[min(100%,16rem)] flex-1">{agentName} changed cells you also edited ({cells}). Your changes are kept.</span>
    <div className="flex flex-wrap gap-2">
      <Button size="sm" onClick={onCompare}>Compare</Button>
      <Button size="sm" variant="outline" onClick={onDownload}>Download my copy</Button>
    </div>
  </div>
}

const known = (value: ConflictValue | undefined) => typeof value === "object" && value ? value : undefined
// The number 2.5 and the text 2.5 read the same: the text says that it is one.
const shown = (value: ConflictValue | undefined, other?: ConflictValue) => value === undefined ? "—" : value === UNKNOWN ? "Couldn’t read this cell" : value === null ? "(empty)"
  : (value.kind ? value.kind === "text" : value.input === undefined) && known(other)?.text === value.text && !sameContent(value, other) ? `${value.text} (text)` : value.text
/** A value of the person's that differs and can't go back into the Sheet exactly. */
const fixedRow = (row: ConflictRow) => !restorable(row) && !sameContent(row.mine, row.agent)

export function SheetConflictCompare({ agentName, comparison, editing, onApply, onLater, onDownload }: {
  agentName: string
  comparison: ConflictComparison | undefined
  /** The person edits this Sheet now: only then can their values go back into it. */
  editing: boolean
  /** Puts the person's value back in these cells (none: all of the agent's stay) and retires the kept copy; rejects with a sentence. */
  onApply(mine: ConflictRow[]): Promise<void>
  onLater(): void
  onDownload(): void
}) {
  const [choices, setChoices] = React.useState<Map<string, ConflictChoice>>(new Map())
  const [busy, setBusy] = React.useState(false)
  const [problem, setProblem] = React.useState<string>()
  const rows = comparison && "rows" in comparison ? comparison.rows : []
  React.useEffect(() => { setChoices(new Map(rows.map(row => [cellKey(row), "mine" as const]))) }, [comparison]) // eslint-disable-line react-hooks/exhaustive-deps -- a new comparison starts from the person's values
  const apply = async (next: Map<string, ConflictChoice>) => {
    setBusy(true); setProblem(undefined)
    try { await onApply(rows.filter(row => next.get(cellKey(row)) === "mine")) }
    catch (error) { setProblem(error instanceof Error && error.message ? error.message : "Your values could not be put back. Your copy is still kept.") }
    finally { setBusy(false) }
  }
  // What the table shows as chosen: a value of theirs that can't go back stays the agent's here, but not in Keep all mine.
  const chosen = () => new Map(rows.map(row => [cellKey(row), fixedRow(row) ? "agent" as const : choices.get(cellKey(row)) ?? "mine" as const]))
  const all = (choice: ConflictChoice) => new Map(rows.map(row => [cellKey(row), choice]))
  const unreadable = rows.filter(unread)
  const unrestorable = rows.filter(row => !unread(row) && fixedRow(row))
  const owner = `${agentName}’s`
  return <section role="region" aria-label="Compare changes" data-testid="sheet-conflict-compare" className="mx-2 my-1.5 grid gap-2 rounded-lg border p-2 text-sm">
    <p className="font-medium">Cells you and {agentName} both changed</p>
    {!comparison && <p role="status" className="text-muted-foreground">Reading both versions…</p>}
    {comparison && "error" in comparison && <p role="status">{comparison.error} Your copy stays in this browser: download it to compare in Excel.</p>}
    {rows.length > 0 && <div className="max-h-64 overflow-auto">
      <table className="w-full border-collapse text-xs">
        <thead><tr className="text-left text-muted-foreground"><th className="p-1">Cell</th><th className="p-1">Before</th><th className="p-1">Yours</th><th className="p-1">{owner}</th><th className="p-1">Keep</th></tr></thead>
        <tbody>{rows.map(row => {
          const key = cellKey(row), choice = choices.get(key) ?? "mine", same = sameContent(row.mine, row.agent), fixed = fixedRow(row)
          return <tr key={key} className="border-t align-top" data-cell={`${row.sheet}!${row.cell}`}>
            <th scope="row" className="p-1 text-left font-normal">{row.sheet}!{row.cell}</th>
            <td className="max-w-40 break-words p-1 text-muted-foreground">{shown(row.before)}</td>
            <td className="max-w-40 break-words p-1">{shown(row.mine, row.agent)}</td>
            <td className="max-w-40 break-words p-1">{shown(row.agent, row.mine)}</td>
            <td className="p-1">{same ? <span className="text-muted-foreground">Same</span>
              : <fieldset className="flex gap-2" aria-label={`Keep for ${row.sheet}!${row.cell}`}>
                <label className="flex items-center gap-1"><input type="radio" name={key} checked={choice === "mine" && !fixed} disabled={busy || fixed} onChange={() => setChoices(c => new Map(c).set(key, "mine"))} />Yours</label>
                <label className="flex items-center gap-1"><input type="radio" name={key} checked={choice === "agent" || fixed} disabled={busy} onChange={() => setChoices(c => new Map(c).set(key, "agent"))} />{owner}</label>
              </fieldset>}</td>
          </tr>
        })}</tbody>
      </table>
    </div>}
    {unreadable.length > 0 && <p data-testid="sheet-conflict-unread" className="text-xs text-muted-foreground">{unreadable.length === 1 ? "One cell" : `${unreadable.length} cells`} couldn’t be read here, so {unreadable.length === 1 ? "it stays" : "they stay"} as in the Sheet now. Download my copy to check {unreadable.length === 1 ? "it" : "them"} in Excel.</p>}
    {unrestorable.length > 0 && <p className="text-xs text-muted-foreground">{unrestorable.length === 1 ? "One of your values" : `${unrestorable.length} of your values`} can’t be put back here exactly (text that would be read as a number, or an error value). Download your copy to take {unrestorable.length === 1 ? "it" : "them"} over by hand.</p>}
    {!editing && rows.length > 0 && <p className="text-xs text-muted-foreground">Start editing the Sheet to put your values back.</p>}
    {problem && <p role="alert" className="text-xs">{problem}</p>}
    <div className="flex flex-wrap gap-2">
      {rows.length > 0 && <>
        <Button size="sm" disabled={busy || !editing} onClick={() => void apply(chosen())}>Apply choices</Button>
        <Button size="sm" variant="outline" disabled={busy || !editing} onClick={() => void apply(all("mine"))}>Keep all mine</Button>
        <Button size="sm" variant="outline" disabled={busy} onClick={() => void apply(all("agent"))}>Keep all {owner}</Button>
      </>}
      <Button size="sm" variant="ghost" disabled={busy} onClick={onLater}>Decide later</Button>
      <Button size="sm" variant="ghost" onClick={onDownload}>Download my copy</Button>
    </div>
  </section>
}
