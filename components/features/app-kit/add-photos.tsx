"use client"

import { useCallback, useId, useRef, useState, useSyncExternalStore } from "react"
import type { DashboardDocument } from "@/lib/pages/artifact-dashboard"
import type { PhotoQueue } from "@/lib/pages/app-kit/photo-queue"
import { useClientNotice } from "./client-notice"
import { useAppKit } from "./context"

/** Adds photos from this device to one entry, one after another. Only for people who may change the App; on an older version it only says how the photos already chosen end. */
export function AddPhotos({ queue, collection, row, title, open = true }: { queue: PhotoQueue; collection: string; row: DashboardDocument; title: string | null; /** The App shows photos here. Otherwise only the ones already chosen are left. */ open?: boolean }) {
  const { access, words: { photos: { add: words } }, write } = useAppKit()
  const { photos, stopped } = useSyncExternalStore(queue.subscribe, useCallback(() => queue.read(collection, row.id), [queue, collection, row.id]))
  const notice = useClientNotice(collection, row)
  const [asked, setAsked] = useState(false)
  const input = useRef<HTMLInputElement>(null)
  const note = useId()
  const saved = photos.filter(photo => photo.state === "saved").length
  const busy = photos.some(photo => photo.state === "waiting" || photo.state === "sending")
  const failed = photos.filter(photo => photo.state === "failed")
  const adds = open && access.remove
  if (!adds && !photos.length && !stopped) return null
  const name = title ? words.to(title) : words.open
  return <div className="app-add-photos">
    <input ref={input} type="file" hidden multiple accept="image/jpeg,image/png,image/webp" aria-label={name} onChange={event => {
      const files = [...event.target.files ?? []]
      // The same photo can be chosen again after a failure.
      event.target.value = ""
      setAsked(false)
      queue.add({ collection, id: row.id }, files)
    }} />
    {adds && (asked && notice ? <>
      <p id={note} className="app-note">{words.notice[notice]}</p>
      <div className="app-replace-buttons">
        <button type="button" className="app-button" data-main autoFocus aria-describedby={note} onClick={() => input.current?.click()}>{words.choose}</button>
        <button type="button" className="app-button" onClick={() => setAsked(false)}>{words.cancel}</button>
      </div>
    </> : <button type="button" className="app-text-button" aria-label={name} onClick={() => { if (notice) setAsked(true); else input.current?.click() }}>{words.open}</button>)}
    <p role="status" className="app-note">{busy ? words.progress(write.number(saved), write.number(photos.length - failed.length)) : saved > 0 ? words.done(write.number(saved)) : ""}</p>
    {failed.length > 0 && <ul className="app-add-failed">{failed.map(photo => <li key={photo.id}>
      <p className="app-problem">{photo.name}: {words.problem[photo.why ?? "other"]}</p>
      <div className="app-replace-buttons">
        <button type="button" className="app-text-button" aria-label={words.of(words.again, photo.name)} onClick={() => queue.retry(photo.id)}>{words.again}</button>
        <button type="button" className="app-text-button" aria-label={words.of(words.drop, photo.name)} onClick={() => queue.drop(photo.id)}>{words.drop}</button>
      </div>
    </li>)}</ul>}
    <p role="alert" className="app-problem">{stopped ? `${words.failed(write.number(stopped.count))} ${words.stopped[stopped.why]}` : failed.length > 0 ? `${words.failed(write.number(failed.length))}${failed.some(photo => photo.why === "off") ? ` ${words.off}` : ""}` : ""}</p>
  </div>
}
