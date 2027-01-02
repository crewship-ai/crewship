"use client"

import { useCallback, useEffect, useId, useRef, useState, type MouseEvent } from "react"
import type { DashboardDocument, EntryPhoto } from "@/lib/pages/artifact-dashboard"
import { useNear, usePhoto } from "./attached-image"
import { useAppKit, type AppActions, type PhotoCopy } from "./context"
import { useZoom } from "./picture-zoom"

/** More than this are counted on the last one; the viewer has them all. */
const SHOWN = 6

/** The photos the server keeps beside one row, and whether clients see the row. A row can wait for that without a photo left. */
export function EntryPhotos({ collection, row, photos, title }: { collection: string; row: DashboardDocument; photos: (EntryPhoto | null)[]; title: string | null }) {
  const { access, source: { actions, data }, words: { photos: words }, write } = useAppKit()
  // The digest is part of the key: a photo put in the place of an open one closes the viewer.
  const pictures = photos.map((photo, index) => photo && ({
    key: `${index}_${photo.large.sha256}`, small: { collection, document: row.id, type: photo.media_type, copy: photo.small },
    photo: { collection, document: row.id, type: photo.media_type, copy: photo.large },
    alt: photo.alt || words.name(write.number(index + 1), write.number(photos.length), title), caption: title,
    remove: actions && access.remove ? { act: async () => {
      const result = await actions.removePhoto(collection, row, photo.large.sha256)
      await actions.refresh()
      return result
    } } : undefined,
  }))
  const { zoom, viewer } = useZoom(pictures.filter(picture => picture !== null))
  // The small copies on screen that could not be read.
  const [failed, setFailed] = useState<readonly string[]>([])
  const report = useCallback((key: string, bad: boolean) => setFailed(old => bad === old.includes(key) ? old : bad ? [...old, key] : old.filter(item => item !== key)), [])
  const more = photos.length - SHOWN
  const of = data.state === "ready" ? data.collections.get(collection) : undefined
  // Rows of a chart that waits are decided about together.
  const decides = actions && access.remove && of?.can_show_photos === true && !of.waiting_set
  return <>
    {photos.length > 0 && <ul className="app-photos" data-one={photos.length === 1 ? "" : undefined}>
      {pictures.slice(0, SHOWN).map((picture, index) => {
        const rest = more > 0 && index === SHOWN - 1 ? write.number(more) : undefined
        return <li key={picture?.key ?? index}>{picture
          ? <Photo id={picture.key} photo={picture.small} alt={picture.alt} more={rest} onZoom={zoom(picture.key)} onFailed={report} />
          : <span className="app-image" data-state="missing"><Missing more={rest} /></span>}</li>
      })}
    </ul>}
    {viewer}
    {decides ? row.photos_shown !== undefined && <ClientSees actions={actions} collection={collection} row={row} shown={row.photos_shown} incomplete={failed.length > 0 || photos.includes(null)} /> : access.remove && row.photos_shown === false && <p className="app-note mt-2">{row.earlier_shown ? words.earlier : words.waiting}</p>}
  </>
}

const Missing = ({ more }: { more?: string }) => <span className="app-image-missing">{useAppKit().words.photos.failed}{more && ` +${more}`}</span>

function Photo({ id, photo, alt, more, onZoom, onFailed }: { id: string; photo: PhotoCopy; alt: string; more?: string; onZoom: (event: MouseEvent<HTMLElement>) => void; onFailed: (id: string, failed: boolean) => void }) {
  const { words } = useAppKit()
  const frame = useRef<HTMLSpanElement>(null)
  const { url, failed, onError } = usePhoto(photo, useNear(frame))
  useEffect(() => { onFailed(id, failed); return () => onFailed(id, false) }, [id, failed, onFailed])
  return <span ref={frame} className="app-image" data-state={failed ? "missing" : url ? "ready" : "loading"}>
    {failed ? <Missing more={more} />
      : url && <button type="button" className="app-zoomable" aria-haspopup="dialog" aria-label={words.enlarge(more ? words.photos.more(alt, more) : alt)} onClick={onZoom}>
        <img src={url} alt={alt} onError={onError} />{more && <span aria-hidden="true" className="app-photos-more">+{more}</span>}
      </button>}
  </span>
}

/** The owner's decision about one row. It names the row as it is on screen, so nothing else is shown than what they looked at. `incomplete`: they cannot see all of it, so they can only hide it. */
function ClientSees({ actions, collection, row, shown, incomplete }: { actions: AppActions; collection: string; row: DashboardDocument; shown: boolean; incomplete: boolean }) {
  const { words: { photos: words } } = useAppKit()
  const sending = useRef(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState<keyof typeof words.problem>()
  const note = useId(), blocked = incomplete && !shown

  const decide = async (next: boolean) => {
    if (sending.current || next && incomplete) return
    sending.current = true; setBusy(true); setFailed(undefined)
    const result = await actions.showEntry(collection, row, next)
    if (result !== "saved") setFailed(result)
    await actions.refresh()
    sending.current = false; setBusy(false)
  }
  return <div className="app-client">
    <p role="status" className="app-note">{shown ? words.shown : row.earlier_shown ? words.earlier : words.waiting}</p>
    <button type="button" className="app-button" aria-disabled={busy || blocked} aria-describedby={blocked ? note : undefined} onClick={() => void decide(!shown)}>{shown ? words.hide : words.show}</button>
    {(row.older_waiting || row.earlier_shown) && <button type="button" className="app-button" aria-disabled={busy} onClick={() => void decide(false)}>{row.earlier_shown ? words.hide : words.keepHidden}</button>}
    {blocked && <p id={note} className="app-note">{words.incomplete}</p>}
    <p role="alert" className="app-problem">{failed ? words.problem[failed] : ""}</p>
  </div>
}
