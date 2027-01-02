"use client"

import { useId, useMemo, useRef, useState } from "react"
import type { AppBlock, AppScreen } from "@/lib/pages/app-kit/check"
import type { DashboardDocument, WaitingSet } from "@/lib/pages/artifact-dashboard"
import { rowsOf } from "@/lib/pages/app-kit/values"
import { useAppKit } from "./context"
import { EntryPhotos } from "./entry-photos"

/** As many as a person can read before they decide about all of them. */
const LISTED = 10
/** What the card of a row draws at most. */
export const CARD_ROWS = 200

/**
 * Entries without photos that wait for the owner and have no card to decide on,
 * such as rows of a table. The data of a chart waits as a whole. The owner reads what each one says and
 * shows the listed ones together.
 */
export function WaitingRows({ screens }: { screens: AppScreen[] }) {
  const { access, source: { actions, data }, words, write } = useAppKit()
  const sending = useRef(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState<keyof typeof words.photos.problem>()
  const { waiting, older, sets } = useMemo(() => {
    const found: { collection: string; row: DashboardDocument }[] = [], older: typeof found = [], sets: { collection: string; name: string; set: WaitingSet; rows: DashboardDocument[] }[] = []
    if (data.state !== "ready") return { waiting: found, older, sets }
    const blocks = screens.flatMap(screen => blocksIn(screen.blocks)), cards = blocks.filter(block => block.type === "cards")
    for (const [collection, of] of data.collections) {
      if (of.can_show_photos !== true) continue
      if (of.waiting_set) {
        const chart = blocks.find(block => block.type === "chart" && block.source.collection === collection)
        sets.push({ collection, name: chart?.type === "chart" && chart.title || collection, set: of.waiting_set, rows: of.documents.filter(row => row.photos_shown === false && !row.kept_hidden) })
        continue
      }
      const onCards = new Set(cards.filter(block => block.source.collection === collection).flatMap(block => rowsOf(of, block.source, CARD_ROWS, write.compare).rows.map(row => row.id)))
      for (const row of of.documents) {
        if (row.older_waiting) older.push({ collection, row })
        else if (row.photos_shown === false && !row.photos && !onCards.has(row.id)) found.push({ collection, row })
      }
    }
    return { waiting: found, older, sets }
  }, [data, screens, write])
  if (!actions || !access.remove) return null
  const listed = waiting.slice(0, LISTED)

  const show = async () => {
    if (sending.current) return
    sending.current = true; setBusy(true); setFailed(undefined)
    for (const { collection, row } of listed) {
      const result = await actions.showEntry(collection, row, true)
      if (result !== "saved") { setFailed(result); break }
    }
    await actions.refresh()
    sending.current = false; setBusy(false)
  }
  return <>{sets.map(item => <SetRows key={item.collection} {...item} />)}{older.length > 0 && <OlderRows rows={older} />}{waiting.length > 0 && <section className="app-card app-waiting" aria-label={words.photos.waitingRows}>
    <p className="font-semibold">{words.photos.waitingRows}</p>
    {listed.length < waiting.length && <p className="app-note tabular-nums">{words.count(write.number(listed.length), write.number(waiting.length))}</p>}
    <ul>{listed.map(({ collection, row }) => <li key={`${collection}/${row.id}`}>
      <span className="font-semibold">{row.id}</span> <span className="app-note">{contentOf(row.value)}</span>
    </li>)}</ul>
    <button type="button" className="app-button" aria-disabled={busy} onClick={() => void show()}>{words.photos.show}</button>
    <p role="alert" className="app-problem">{failed ? words.photos.problem[failed] : ""}</p>
  </section>}</>
}

/** All data of a chart that waits. The rows are listed, so the owner reads what they show. */
function SetRows({ collection, name, set, rows }: { collection: string; name: string; set: WaitingSet; rows: DashboardDocument[] }) {
  const { source: { actions }, words: { photos: { set: words, problem, moreOlder } }, write } = useAppKit()
  const sending = useRef(false)
  const [busy, setBusy] = useState(false)
  const [shown, setShown] = useState(LISTED)
  const [failed, setFailed] = useState<keyof typeof problem>()
  // The question is about the data as it was read; other data asks again.
  const [asked, setAsked] = useState<string>()
  const running = set.refresh === "running", asks = asked === set.digest && !running
  const note = useId()
  const decide = async (next: boolean) => {
    if (!actions || sending.current || next && running) return
    sending.current = true; setBusy(true); setFailed(undefined); setAsked(undefined)
    const result = await actions.showSet(collection, set.digest, next)
    if (result !== "saved") setFailed(result)
    await actions.refresh()
    sending.current = false; setBusy(false)
  }
  return <section className="app-card app-waiting" aria-label={words.title(name)}>
    <p className="font-semibold">{words.title(name)}</p>
    <p role="status" className="app-note">{set.hidden ? words.hidden : set.earlier_shown ? words.earlier : words.none}{set.refresh && ` ${words[set.refresh]}`}</p>
    {rows.length > 0 && <p className="app-note tabular-nums">{words.rows(write.number(rows.length))}</p>}
    <ul>{rows.slice(0, shown).map(row => <li key={row.id}><span className="font-semibold">{row.id}</span> <span className="app-note">{contentOf(row.value)}</span></li>)}</ul>
    {rows.length > shown && <button type="button" className="app-text-button" onClick={() => setShown(shown + 100)}>{moreOlder}</button>}
    {asks && <p id={note}>{words.ask(write.number(rows.length))}{set.refresh === "failed" && ` ${words.failed}`}</p>}
    <div className="app-client">{asks ? <>
      {/* The keys make another button of it, so a double click does not confirm. */}
      <button key="confirm" type="button" className="app-button" data-main autoFocus aria-describedby={note} onClick={() => void decide(true)}>{words.confirm}</button>
      <button key="cancel" type="button" className="app-button" onClick={() => setAsked(undefined)}>{words.cancel}</button>
    </> : <>
      <button type="button" className="app-button" aria-disabled={busy || running} onClick={() => { if (!busy && !running) setAsked(set.digest) }}>{words.show}</button>
      {!set.hidden && <button type="button" className="app-button" aria-disabled={busy} onClick={() => void decide(false)}>{words.hide}</button>}
    </>}</div>
    <p role="alert" className="app-problem">{failed ? failed === "changed" ? words.changed : problem[failed] : ""}</p>
  </section>
}

const OLDER = 20

/** Entries that waited before the server kept why. Their number stays in sight; opened, each has its own decision. */
function OlderRows({ rows }: { rows: { collection: string; row: DashboardDocument }[] }) {
  const { words, write } = useAppKit()
  const [open, setOpen] = useState(false)
  const [shown, setShown] = useState(OLDER)
  const listed = rows.slice(0, shown)
  return <section className="app-card app-waiting" aria-label={words.photos.older(write.number(rows.length))}>
    <button type="button" className="app-text-button" aria-expanded={open} onClick={() => setOpen(!open)}>{words.photos.older(write.number(rows.length))}</button>
    {open && <>
      {listed.length < rows.length && <p className="app-note tabular-nums">{words.count(write.number(listed.length), write.number(rows.length))}</p>}
      <ul>{listed.map(({ collection, row }) => <li key={`${collection}/${row.id}`}>
        <span className="font-semibold">{row.id}</span> <span className="app-note">{contentOf(row.value)}</span>
        <EntryPhotos collection={collection} row={row} photos={row.photos ?? []} title={row.id} />
      </li>)}</ul>
      {listed.length < rows.length && <button type="button" className="app-text-button" onClick={() => setShown(shown + OLDER)}>{words.photos.moreOlder}</button>}
    </>}
  </section>
}

const blocksIn = (blocks: AppBlock[]): AppBlock[] => blocks.flatMap(block => {
  switch (block.type) {
    case "section": return blocksIn(block.blocks)
    case "columns": return block.columns.flatMap(column => blocksIn(column.blocks))
    case "tabs": return block.tabs.flatMap(tab => blocksIn(tab.blocks))
    default: return [block]
  }
})

/** Everything in the row, also what no block draws: the owner decides about all of it. */
export const contentOf = (value: unknown): string => value !== null && typeof value === "object" && !Array.isArray(value)
  ? Object.entries(value).map(([field, item]) => `${field}: ${typeof item === "string" ? item : JSON.stringify(item)}`).join(" · ")
  : typeof value === "string" ? value : JSON.stringify(value)
