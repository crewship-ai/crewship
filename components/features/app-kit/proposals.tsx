"use client"

import { useRef, useState, type MouseEvent } from "react"
import type { Decided, Decision, Proposal } from "@/lib/pages/artifact-proposals"
import { usePhoto, useNear } from "./attached-image"
import { useAppKit, type AppActions } from "./context"
import { useZoom } from "./picture-zoom"
import { contentOf } from "./waiting-rows"

const LISTED = 5

/**
 * What an agent proposed and nobody else sees yet: one text or one photo at a
 * time, with a decision about each. The person whose message it came from, but
 * who does not own the App, only reads it.
 */
export function Proposals() {
  const { source: { actions, proposals }, words: { proposals: words, photos }, write } = useAppKit()
  const [all, setAll] = useState(false)
  const waiting = proposals?.proposals ?? []
  const { zoom, viewer } = useZoom(waiting.flatMap(({ id, collection, document, content }) => "photo" in content && content.photo
    ? [{ key: id, photo: { collection, document, proposal: id, type: content.photo.media_type, copy: content.photo.large }, alt: content.photo.alt || photos.name("1", "1", document), caption: document }] : []))
  if (!proposals || !actions || !waiting.length) return null
  const listed = all ? waiting : waiting.slice(0, LISTED)
  const said = proposals.canDecide ? words : words.others, title = said.title(write.number(waiting.length))
  return <section className="app-card app-waiting" aria-label={title}>
    <p className="font-semibold tabular-nums">{title}</p>
    <p className="app-note">{said.note}</p>
    <ul>{listed.map(item => <Item key={item.id} item={item} actions={proposals.canDecide ? actions : null} onZoom={zoom(item.id)} />)}</ul>
    {listed.length < waiting.length && <button type="button" className="app-text-button" onClick={() => setAll(true)}>{words.all(write.number(waiting.length))}</button>}
    {viewer}
  </section>
}

function Item({ item, actions, onZoom }: { item: Proposal; actions: AppActions | null; onZoom: (event: MouseEvent<HTMLElement>) => void }) {
  const { source: { data }, words: { proposals: words, photos: { show } } } = useAppKit()
  const sending = useRef(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState<Exclude<Decided, "saved">>()
  // The photo is loaded and on screen; nobody decides about one they cannot see.
  const [seen, setSeen] = useState(false)
  const { content, document, stale } = item
  const photo = "photo" in content, ready = !photo || seen
  const clients = data.state === "ready" && data.collections.get(item.collection)?.has_clients === true

  const decide = async (decision: Decision) => {
    if (sending.current || !actions) return
    sending.current = true; setBusy(true); setFailed(undefined)
    const result = await actions.decide(item.id, decision)
    if (result !== "saved") setFailed(result)
    await actions.refresh()
    sending.current = false; setBusy(false)
  }
  const button = (decision: Decision, label: string, blocked = false) =>
    <button type="button" className="app-button" aria-label={`${label}: ${document}, ${photo ? content.photo?.alt || words.photo : words.text}`} aria-disabled={busy || blocked} onClick={() => { if (!blocked) void decide(decision) }}>{label}</button>
  return <li className="app-proposal">
    <p><span className="font-semibold">{document}</span> <span className="app-note">{photo ? content.photo?.alt || words.photo : contentOf(content.value)}</span></p>
    {photo && <Picture item={item} onZoom={onZoom} onSeen={setSeen} />}
    {item.no_place && <p className="app-note">{words.noPlace}</p>}
    {stale && <p className="app-note">{words.stale}</p>}
    {!stale && clients && item.can_accept && !item.can_show && <p className="app-note">{words.first}</p>}
    {actions && <div className="app-client">
      {item.can_accept && button("accept", words.accept, !ready)}
      {item.can_show && button("show", show, !ready)}
      {button("discard", words.discard)}
      <p role="alert" className="app-problem">{failed ? words.problem[failed] : ""}</p>
    </div>}
  </li>
}

function Picture({ item: { id, collection, document, content }, onZoom, onSeen }: { item: Proposal; onZoom: (event: MouseEvent<HTMLElement>) => void; onSeen: (seen: boolean) => void }) {
  const { words } = useAppKit()
  const frame = useRef<HTMLSpanElement>(null)
  const photo = "photo" in content ? content.photo : null
  const { url, failed, onError } = usePhoto(photo ? { collection, document, proposal: id, type: photo.media_type, copy: photo.small } : undefined, useNear(frame))
  const alt = photo?.alt || words.proposals.photo, missing = failed || !photo
  return <span ref={frame} className="app-image" data-state={missing ? "missing" : url ? "ready" : "loading"}>
    {missing ? <span className="app-image-missing">{words.photos.failed}</span>
      : url && <button type="button" className="app-zoomable" aria-haspopup="dialog" aria-label={words.enlarge(alt)} onClick={onZoom}><img src={url} alt={alt} onLoad={() => onSeen(true)} onError={() => { onSeen(false); onError() }} /></button>}
  </span>
}
