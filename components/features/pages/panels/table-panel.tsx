"use client"

import * as React from "react"
import { Table2 } from "lucide-react"

import { panelMotion } from "@/components/features/pages/panel-motion"
import { defaultEmptyHint, panelGate, provenanceProducedAt } from "./freshness"
import {
  FailedValue,
  NeverProducedValue,
  PanelAge,
  PanelFrame,
  resolveNow,
} from "./panel-frame"
import { TableView, useTableChanges } from "./table-view"
import type { PanelProps, TablePayload } from "./types"

/**
 * `table.v1` — a semantic `<table>` that collapses to a card list in a narrow
 * container (§3, §9).
 *
 * The collapse is a `@container` query on the panel's own box, not a viewport
 * breakpoint: a table panel with `span: 4` is narrow on a 27" monitor, and a
 * viewport breakpoint would keep showing it six columns of nothing.
 *
 * **The card form is a property list, not a stack of stat blocks.** When the
 * table collapses, each row becomes label/value pairs — and the product already
 * has exactly one way to draw a label/value pair: `components/layout/property-row.tsx`.
 * The card list carries PropertyRow's TYPE exactly (120px label column, `gap-3`,
 * a 12px medium muted label over a 14px value) so a collapsed table reads as the
 * same product as an issue detail pane. It spells those sizes as the Pages
 * register's `.type-page-meta` and `.type-page-value` (`app/globals.css`), which
 * are the same two `--typo-*` tokens PropertyRow's `text-label`/`text-body`
 * resolve to — one scale, two names for two surfaces.
 *
 * It does not literally render `PropertyRow`: this list is a `<dl>` with real
 * `<dt>`/`<dd>` elements, so the key/value relationship survives into the
 * accessibility tree and every cell keeps the `data-slot`/`data-basis`
 * attributes the em-dash rule is asserted through. PropertyRow is a `div` with
 * a children slot and can carry neither.
 *
 * What it must NOT be is what it was: an 11px uppercase tracked label over a
 * value at the inherited 16px, which is the stat-block idiom and made a narrow
 * table panel read as a different product from the panel beside it.
 *
 * ## Where it DEPARTS from PropertyRow, and why (the density of a stack)
 *
 * PropertyRow's rhythm — `py-2` and a hairline under every pair but the last —
 * is right for ONE property list. This is N of them. On the live `flotila` page
 * a `span: 4` table panel is five columns by three rows: fifteen pairs, fifteen
 * rules, in a quarter-width column. Every row is individually correct and the
 * stack is a wall, which is the complaint that produced this change.
 *
 * A property list is READ; a stack of property lists is scanned first and read
 * second, and the two want opposite things. So two measurements move, and only
 * these two:
 *
 *  1. **The interior hairlines go.** PropertyRow's rule separates pairs inside
 *     one list, where the card boundary is far away and the eye has to track
 *     across a gap from a 120px label to a distant value. Repeat that list three
 *     times and the rule is no longer the strongest line on screen — the card's
 *     own border is — and twelve interior rules stop being structure and become
 *     texture. Separation moves up one level: per card, which is where the
 *     grouping actually is. Each card already has a border and a tinted surface
 *     saying so; the rules were saying it a second time, badly.
 *  2. **`py-2` becomes `py-1` inside a card, and the card's own padding grows to
 *     `py-2` to pay for it.** The padding a pair needs is the padding that keeps
 *     it off the rule above and below it. With no rules there is nothing to
 *     clear, and the pair only has to stay off its neighbours. The card gains
 *     the breathing room at its edges, where it separates one row of data from
 *     the next, instead of spending it fifteen times in the middle.
 *
 * Together that is roughly a fifth of the panel's height and all of its stripe
 * texture, with nothing made smaller — which is the house's own answer to
 * density, written into `app/globals.css`: *"the density this product wants
 * comes from how much fits in a card, not from how small the letters are."*
 *
 * What was considered and rejected: shrinking the type (the register exists
 * precisely to stop that, and the owner's complaint was that the type reads too
 * small already); and hiding rows on this page (three workstations, and the
 * third one is the one you are looking for). A cap does exist — see
 * `CARD_CAP` — but it is a bound on the unbounded case, not a fix for this one.
 *
 * ## What moves (epic #1935), and the one thing that must not
 *
 * A CELL whose value changed is marked, briefly. That is the whole of it: the
 * unit of change in a table is the cell, and marking the row would say that
 * five values moved when one did.
 *
 * **Nothing here animates layout, and that is a hard rule rather than a
 * preference.** A row appearing fades its ink in over 240 ms; it takes its full
 * height from the first frame, so nothing below it moves. A row that goes away
 * is gone in the same frame — an exit animation would keep a row on screen for
 * a quarter-second after the producer stopped reporting it, which is the one
 * thing this product's freshness contract is about. An animation that reflows
 * the panel while somebody is reading it is worse than no animation, and both
 * a height tween on enter and a fade-out on exit are exactly that.
 */
export function TablePanel({ panel, data, now, publicView = false, className }: PanelProps) {
  const clock = resolveNow(now)
  const gate = panelGate(data)
  const payload = (data.payload ?? {}) as TablePayload
  const motion = panelMotion(panel, data)
  const drawing = useTableChanges(payload, motion.animatable)

  let body: React.ReactNode
  if (gate.kind === "failed") {
    body = (
      <FailedValue
        failure={data.failure}
        publicView={publicView}
        producedAt={provenanceProducedAt(data.provenance)}
        now={clock}
      />
    )
  } else if (gate.kind === "never") {
    body = <NeverProducedValue hint={data.emptyHint?.trim() || defaultEmptyHint(panel)} />
  } else if (drawing.columns.length === 0) {
    // A payload with no columns is a produced payload that describes nothing —
    // still not an em dash, because the producer did run.
    body = (
      <p className="type-page-value text-muted-foreground">
        The latest push declared no columns. Add a `columns` array to the payload.
      </p>
    )
  } else {
    body = (
      <TableView
        drawing={drawing}
        dimmed={gate.dimmed}
        age={
          gate.dimmed ? (
            <PanelAge producedAt={provenanceProducedAt(data.provenance)} now={clock} />
          ) : null
        }
      />
    )
  }

  return (
    <PanelFrame
      panel={panel}
      data={data}
      now={clock}
      publicView={publicView}
      className={className}
      icon={Table2}
    >
      {body}
    </PanelFrame>
  )
}
