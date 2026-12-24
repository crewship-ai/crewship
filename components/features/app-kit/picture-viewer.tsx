"use client"

import { useState } from "react"
import { ChevronLeft, ChevronRight, Maximize2, Minimize2, Trash2, X } from "lucide-react"
import { Dialog } from "radix-ui"
import { usePhoto, usePicture } from "./attached-image"
import { useBackGesture } from "./back-gesture"
import { useAppKit } from "./context"
import { picturePath } from "@/lib/pages/app-kit/check"
import type { Picture } from "./picture-zoom"
import { ReplaceFile } from "./replace-file"

/** The pictures of one block over the whole screen, fetched when the first one is opened. */
export function PictureViewer({ picture, at, count, onMove, onClose, onClosed }: { picture: Picture; at: number; count: number; onMove: (step: number) => void; onClose: () => void; onClosed: () => void }) {
  const { lang, words, write } = useAppKit()
  // A drawing has to be read at its own size; only for the picture it was asked for.
  const [full, setFull] = useState<string>()
  const attached = usePicture(picture.path, true), photo = usePhoto(picture.photo, true)
  const { url, failed, onError } = picture.photo ? photo : attached
  const whole = full === picture.key
  // Bound to the picture it was asked for: moving on is an answer too.
  const [asked, setAsked] = useState<string>(), [busy, setBusy] = useState(false)
  const [refused, setRefused] = useState<{ key: string; why: "changed" | "denied" | "unknown" }>()
  const { remove } = picture, { photos: { remove: says } } = words
  const take = async () => {
    if (busy || !remove) return
    setBusy(true); setRefused(undefined)
    const result = await remove.act()
    setBusy(false); setAsked(undefined)
    if (result !== "saved") setRefused({ key: picture.key, why: result })
  }
  useBackGesture(onClose)
  return <Dialog.Root open onOpenChange={open => { if (!open) onClose() }}>
    <Dialog.Portal>
      <Dialog.Content className="app-zoom" lang={lang} aria-describedby={undefined} onCloseAutoFocus={event => { event.preventDefault(); onClosed() }}
        onKeyDown={event => {
          // At its own size the arrows scroll the picture.
          const step = whole ? 0 : event.key === "ArrowLeft" ? -1 : event.key === "ArrowRight" ? 1 : 0
          if (step && at + step >= 0 && at + step < count) { event.preventDefault(); onMove(step) }
        }}>
        <div className="app-zoom-bar">
          <Dialog.Title className="app-zoom-title">{picture.caption || picture.alt}</Dialog.Title>
          <button type="button" aria-label={whole ? words.fit : words.actual} onClick={() => setFull(whole ? undefined : picture.key)}>{whole ? <Minimize2 aria-hidden /> : <Maximize2 aria-hidden />}</button>
          {remove && <button type="button" aria-label={says.open} aria-expanded={asked === picture.key} onClick={() => setAsked(asked === picture.key ? undefined : picture.key)}><Trash2 aria-hidden /></button>}
          <Dialog.Close aria-label={words.close}><X aria-hidden /></Dialog.Close>
        </div>
        {remove && asked === picture.key && <div className="app-zoom-ask">
          <p>{says.ask}</p>
          <button type="button" autoFocus onClick={() => setAsked(undefined)}>{says.keep}</button>
          <button type="button" aria-disabled={busy} onClick={() => void take()}>{says.yes}</button>
        </div>}
        <p role="alert" className="app-zoom-said">{refused?.key === picture.key ? says.failed[refused.why] : ""}</p>
        <div className="app-zoom-picture" data-full={whole ? "" : undefined} tabIndex={whole ? 0 : undefined} role={whole ? "group" : undefined} aria-label={whole ? picture.alt : undefined}>
          {failed ? <p>{words.noPictureOf(picture.alt)}</p> : url && <img key={url} src={url} alt={picture.alt} onError={onError} />}
        </div>
        {!picture.photo && picturePath(picture.path) && <ReplaceFile key={picture.key} path={picture.path} title={picture.alt} leave={onClose} />}
        {count > 1 && <div className="app-zoom-bar">
          <button type="button" aria-label={words.previous} aria-disabled={at === 0} onClick={() => { if (at > 0) onMove(-1) }}><ChevronLeft aria-hidden /></button>
          <p role="status" className="tabular-nums">{words.count(write.number(at + 1), write.number(count))}</p>
          <button type="button" aria-label={words.next} aria-disabled={at === count - 1} onClick={() => { if (at < count - 1) onMove(1) }}><ChevronRight aria-hidden /></button>
        </div>}
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}
