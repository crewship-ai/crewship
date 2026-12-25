"use client"

import * as React from "react"

import { cn } from "@/lib/utils"
import { useKeyedChanges } from "@/components/features/pages/panel-motion"
import { EM_DASH } from "./freshness"
import { PanelValue } from "./panel-value"
import type { TableAlign, TableCell, TableColumn, TablePayload, TableRow } from "./types"

/*
 * The inside of `table.v1`, without the panel around it: no frame, state,
 * actions or producer. `table-panel.tsx` puts it in a panel and says why it
 * looks and moves the way it does.
 */

/** The table of this payload and what changed in it. A hook of its own, so the panel keeps it while it shows a failure. */
export function useTableChanges(payload: TablePayload, animatable: boolean) {
  const rows = Array.isArray(payload.rows) ? payload.rows : []
  const columns = resolveColumns(payload.columns, rows)
  const rowKeys = tableRowKeys(rows, columns)
  const cellSignatures = new Map<string, string>()
  rows.forEach((row, i) => {
    columns.forEach((col, ci) => {
      cellSignatures.set(cellKey(rowKeys[i], col.key), cellSignature(cellOf(row, col.key, ci)))
    })
  })
  const { changed, entered } = useKeyedChanges(cellSignatures, animatable)
  return { rows, columns, rowKeys, changed, entered }
}

/** A table, or a card per row where it is narrow. It needs at least one column. */
export function TableView({
  drawing: { rows, columns, rowKeys, changed, entered },
  dimmed = false,
  age,
}: {
  drawing: ReturnType<typeof useTableChanges>
  dimmed?: boolean
  /** How old rows are that are no longer current. */
  age?: React.ReactNode
}) {
  return (
    <div className="flex flex-col gap-2">
      {age}
      <PanelValue basis="measured" dimmed={dimmed}>
        {rows.length === 0 ? (
          <p className="type-page-value text-muted-foreground">
            No rows in the latest push. The producer ran and returned an empty set.
          </p>
        ) : (
          <div data-slot="panel-container" className="@container/panel">
            <div className="overflow-x-auto">
              <table className="type-page-value hidden w-full border-collapse @md/panel:table">
                <thead>
                  <tr className="border-b border-border/60">
                    {columns.map((col) => (
                      <th
                        key={col.key}
                        data-key={col.key}
                        scope="col"
                        className={cn(
                          "type-page-label px-2 py-1.5 text-muted-foreground",
                          alignClass(col.align),
                        )}
                      >
                        {col.label ?? col.key}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {rows.map((row, i) => (
                    <tr
                      key={rowKeys[i]}
                      data-panel-enter={
                        isRowEntering(rowKeys[i], columns, entered) ? "new" : "idle"
                      }
                      className="border-b border-border/40 last:border-0"
                    >
                      {columns.map((col, ci) => (
                        <Cell
                          key={col.key}
                          as="td"
                          column={col}
                          value={cellOf(row, col.key, ci)}
                          marked={changed.has(cellKey(rowKeys[i], col.key))}
                        />
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            {/* The same rows, one card each, for a narrow panel. */}
            <TableCards
              columns={columns}
              rows={rows}
              rowKeys={rowKeys}
              changed={changed}
              entered={entered}
            />
          </div>
        )}
      </PanelValue>
    </div>
  )
}

/**
 * How many cards a collapsed table draws before it offers the rest behind a
 * click.
 *
 * The cap is on the CARD form only, and that asymmetry is the argument for it.
 * A wide table spends one row of height per payload row; the card form spends
 * one row per CELL, so the same `maxItems: 200` payload (§11b.12) that is a
 * long-but-ordinary table in a `span: 12` panel is five to ten times that in a
 * `span: 4` column — a panel with no upper bound on its height, inside a page
 * of panels that all have one. §11b.12 accepts 200 rows explicitly because it
 * is "more than anyone reads and more than we will virtualise"; this is the
 * client honouring the second half of that sentence.
 *
 * Eight, because it has to be past every table a human authors for a narrow
 * panel and short of the ones a script generates. The live `flotila` page has
 * three, so nothing on the page that prompted this change is hidden by it —
 * that density was fixed by the rhythm above, not here.
 *
 * Nothing is hidden silently: the button states the true total, so a reader
 * who has only ever seen the collapsed form still knows how many rows exist.
 */
const CARD_CAP = 8

/**
 * The card list. A component rather than an inline map because it is the one
 * part of this panel that holds state — the cap's disclosure — and because the
 * measurements it departs from PropertyRow on are worth one place to read.
 */
function TableCards({
  columns,
  rows,
  rowKeys,
  changed,
  entered,
}: {
  columns: TableColumn[]
  rows: TableRow[]
  rowKeys: string[]
  changed: ReadonlySet<string>
  entered: ReadonlySet<string>
}) {
  const [showAll, setShowAll] = React.useState(false)
  const capped = rows.length > CARD_CAP && !showAll
  const visible = capped ? rows.slice(0, CARD_CAP) : rows

  return (
    <div data-slot="table-cards" className="flex flex-col gap-2 @md/panel:hidden">
      <ul data-slot="table-card-list" className="flex flex-col gap-2">
        {visible.map((row, i) => (
          <li
            key={rowKeys[i]}
            data-slot="table-card"
            data-panel-enter={isRowEntering(rowKeys[i], columns, entered) ? "new" : "idle"}
            className="rounded-lg border border-border/60 bg-surface-subtle px-3 py-2"
          >
            {/*
             * One grid for the whole card, not one per pair: the label column
             * is then a single track and every value in the card starts on the
             * same x, which is the alignment a stack of per-pair grids quietly
             * loses. `minmax(0,120px)` is PropertyRow's 120px, allowed to
             * shrink rather than overflow when a `span: 4` panel gets narrow.
             *
             * `items-center` on the label is PropertyRow's, and it is safe here
             * now: it was `items-stretch` only so that a value wrapping to two
             * lines could not break the pair's hairline into two segments at
             * different heights. There is no hairline inside a card any more —
             * see the file header — so the constraint it existed for is gone.
             */}
            <dl className="type-page-value grid grid-cols-[minmax(0,120px)_minmax(0,1fr)] gap-x-3">
              {columns.map((col, ci) => (
                <React.Fragment key={col.key}>
                  <dt
                    data-slot="table-card-label"
                    className="type-page-meta flex items-center py-1 font-medium text-muted-foreground"
                  >
                    {col.label ?? col.key}
                  </dt>
                  <Cell
                    as="dd"
                    column={col}
                    value={cellOf(row, col.key, ci)}
                    marked={changed.has(cellKey(rowKeys[i], col.key))}
                    className="py-1"
                  />
                </React.Fragment>
              ))}
            </dl>
          </li>
        ))}
      </ul>
      {rows.length > CARD_CAP ? (
        <button
          type="button"
          data-slot="table-cards-toggle"
          data-expanded={showAll ? "true" : "false"}
          onClick={() => setShowAll((v) => !v)}
          className="type-page-meta self-start rounded-md px-1 py-0.5 text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
        >
          {capped ? `Show all ${rows.length} rows` : `Show first ${CARD_CAP}`}
        </button>
      ) : null}
    </div>
  )
}

/**
 * One cell. A `null` cell is "no basis" and renders the em dash; a `0` is a
 * measured zero and renders `0` (§9b.4) — the same rule the panel value obeys,
 * applied per cell.
 *
 * An empty string is DATA, not an em dash. `panel.table.v1.json` says so —
 * *"`null` is no data and renders as an em dash, which is a different claim
 * from `0` or an empty string"* — and Go agrees: `Cell.IsNoData()` in
 * internal/pages/payload.go is true for JSON null alone. A client that drew a
 * dash over `""` would be reporting "we have nothing to look at" about a cell
 * the producer deliberately emptied, which is the one glyph in this product
 * that must mean the same thing on both sides of the wire.
 *
 * Two presentation rules ride along, and both are here rather than at the two
 * call sites so a `<td>` and its `<dd>` can never drift apart:
 *
 *  - **`tabular-nums` on every cell, not only on numeric ones.** The alignment
 *    a column of figures needs is a property of the COLUMN, and a producer that
 *    pushes a port as `"8083"` must line up under one that pushes `8083`. The
 *    feature only changes the advance width of digit glyphs, so it costs a cell
 *    of words nothing; making it conditional on the JS type would leave the one
 *    case that actually matters — the stringly-typed payload — unaligned.
 *  - **The declared alignment holds in the card form too.** `align: "right"` is
 *    a statement about the value, not about which of the two layouts is on
 *    screen, so the `<dd>` right-aligns inside its grid track exactly as the
 *    `<td>` does inside its column.
 *
 * There is deliberately no colour here. §3 reserves the status colours, and a
 * cell tinted on the strength of its own value would be this panel inventing a
 * second, unlabelled status vocabulary — green in a table that means neither
 * "ok" nor "series 3" but "some number this component decided it liked".
 */
function Cell({
  as: As,
  column,
  value,
  marked = false,
  className,
}: {
  as: "td" | "dd"
  column: TableColumn
  value: TableCell
  /** This cell's value differs from the last payload's (epic #1935). */
  marked?: boolean
  className?: string
}) {
  const missing = value === null || value === undefined
  return (
    <As
      data-slot="table-cell"
      data-key={column.key}
      data-basis={missing ? "none" : "measured"}
      // In both states, like `data-panel-arrival` on the cell above: the fact
      // is in the DOM for every reader, and only the paint is negotiable.
      data-panel-change={marked ? "marked" : "idle"}
      className={cn(
        "tabular-nums",
        As === "td" ? "px-2 py-1.5" : "type-page-value min-w-0 break-words text-foreground",
        alignClass(column.align),
        missing && "text-muted-foreground-soft",
        className,
      )}
    >
      {missing ? EM_DASH : formatCell(value)}
    </As>
  )
}

function formatCell(value: TableCell): string {
  if (typeof value === "boolean") return value ? "yes" : "no"
  return String(value)
}

// ── row identity, and what "this cell changed" is allowed to mean ─────────

/**
 * A stable identity per row, used both as the React key and as the anchor for
 * the change marks — one identity, so a mark and the `<td>` it lands on can
 * never disagree.
 *
 * **The first column, when it is a key, and the position otherwise.** §3 gives
 * `table.v1` no id field, so the panel has to infer one or say nothing. The
 * first column is a key in practice and by convention — `klon` on the live
 * `flotila` page is `crewship_1/2/3` — and using it means a table sorted by a
 * value keeps its rows' identities when they swap places, which is precisely
 * when a positional key would report five cells as "changed" because the rows
 * moved. When the first column is not distinct across every row, or has a gap
 * in it, the inference is refused outright and the index is used: a WRONG
 * identity produces marks that are lies, and the index at least only produces
 * marks that are uninformative.
 */
function tableRowKeys(rows: TableRow[], columns: TableColumn[]): string[] {
  const first = columns[0]
  if (first) {
    const natural = rows.map((row) => {
      const v = cellOf(row, first.key, 0)
      if (v === null || v === undefined) return null
      const text = formatCell(v)
      return text === "" ? null : `${first.key}=${text}`
    })
    if (natural.every((k): k is string => k !== null) && new Set(natural).size === natural.length) {
      return natural
    }
  }
  return rows.map((_, i) => `#${i}`)
}

function cellKey(rowKey: string, columnKey: string): string {
  return `${rowKey}\u0000${columnKey}`
}

/**
 * What a cell has to change for the mark to fire: the text a reader sees, plus
 * the em-dash boundary. `null` and `""` render differently and mean different
 * things (§9b.4), so they must not share a signature.
 */
function cellSignature(value: TableCell): string {
  if (value === null || value === undefined) return "\u0000none"
  return formatCell(value)
}

/**
 * A row is arriving only if EVERY one of its cells is new — which is what a
 * row the previous payload did not contain looks like, and what a row that
 * merely changed never does.
 */
function isRowEntering(
  rowKey: string,
  columns: TableColumn[],
  entered: ReadonlySet<string>,
): boolean {
  if (columns.length === 0 || entered.size === 0) return false
  return columns.every((col) => entered.has(cellKey(rowKey, col.key)))
}

function alignClass(align?: TableAlign | null): string {
  if (align === "right") return "text-right"
  if (align === "center") return "text-center"
  return "text-left"
}

/** Keyed rows are the documented shape; positional rows index into columns. */
function cellOf(row: TableRow, key: string, index: number): TableCell {
  if (Array.isArray(row)) return row[index]
  if (row && typeof row === "object") {
    return Object.prototype.hasOwnProperty.call(row, key)
      ? (row as Record<string, TableCell>)[key]
      : null
  }
  return null
}

/**
 * §3 gives `columns[{key,label,align?}]`. When a producer omits them entirely
 * the keys of the first keyed row are the next best truth — better than a
 * blank panel, and it is the only inference made anywhere in this file.
 */
function resolveColumns(
  declared: TableColumn[] | null | undefined,
  rows: TableRow[],
): TableColumn[] {
  const valid = Array.isArray(declared)
    ? declared.filter((c): c is TableColumn => Boolean(c) && typeof c.key === "string" && c.key !== "")
    : []
  if (valid.length > 0) return valid
  const first = rows.find((r) => r && typeof r === "object" && !Array.isArray(r))
  if (!first) return []
  return Object.keys(first as Record<string, TableCell>).map((key) => ({ key, label: key }))
}
