"use client"

import { useEffect, useRef, useState } from "react"
import { picturePath } from "@/lib/pages/app-kit/check"
import { savedNote } from "@/lib/pages/app-kit/file-places"
import type { PhotoProblem } from "@/lib/pages/app-kit/photo-queue"
import { isPicture } from "@/lib/pages/app-kit/is-picture"
import { useAppKit, type Replaced } from "./context"

/** Pictures an App cannot show; the server does not take them either. */
const OTHER_PICTURES = new Set([".svg", ".avif", ".heic", ".heif", ".bmp", ".tif", ".tiff"])
const extensionOf = (name: string) => /\.[a-z0-9]+$/i.exec(name)?.[0].toLowerCase() ?? ""

type Failure = "kind" | Extract<Replaced, { failed: string }>["failed"]

/**
 * Puts a file from this device in the place of the one a block shows. Only
 * people who may change the App see it. A picture can be of another type than
 * the one before. `leave` is called before sharing opens.
 */
export function ReplaceFile({ path, title, leave }: { path: string; title: string; leave?: () => void }) {
  const { access, files, onChanged, sharing, source, words: { photos, replace: words } } = useAppKit()
  const [open, setOpen] = useState(false), [done, setDone] = useState(0), [clients, setClients] = useState(false)
  const [sending, setSending] = useState<AbortController>()
  const [failed, setFailed] = useState<Failure>(), [why, setWhy] = useState<PhotoProblem>("other")
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => () => sending?.abort(), [sending])
  const extension = extensionOf(path), picture = picturePath(path)
  const { actions } = source
  if (!actions || !access.remove || !extension || OTHER_PICTURES.has(extension)) return null

  const send = async (file: File) => {
    setFailed(undefined)
    if (picture && !isPicture(file)) { setWhy("type"); setFailed("photo"); return }
    if (!picture && extensionOf(file.name) !== extension) { setFailed("kind"); return }
    const controller = new AbortController()
    setSending(controller)
    const saved = await actions.replaceFile(path, words.of(title), file, controller.signal)
    setSending(undefined)
    if ("version" in saved) {
      setOpen(false); setDone(saved.version); setClients(saved.clients === true)
      onChanged?.()
    } else if (!controller.signal.aborted) { setFailed(saved.failed); if (saved.failed === "photo") setWhy(saved.why) }
  }
  // Said until readers have it.
  const waits = done > (sharing?.version ?? 0), note = savedNote(words, waits, done > 0, clients)
  return <div className="app-replace">
    {!open ? <button type="button" className="app-text-button" aria-label={files.has(path) ? words.of(title) : undefined} onClick={() => { setOpen(true); setDone(0); setFailed(undefined) }}>{files.has(path) ? words.open : words.add}</button> : <>
      <p className="app-note">{picture ? words.picture : words.note}</p>
      <input ref={input} type="file" hidden accept={picture ? "image/jpeg,image/png,image/webp,image/gif" : extension} aria-label={words.of(title)} onChange={event => {
        const file = event.target.files?.[0]
        // The same file can be chosen again after a failure.
        event.target.value = ""
        if (file) void send(file)
      }} />
      <div className="app-replace-buttons">
        <button type="button" className="app-button" data-main autoFocus disabled={Boolean(sending)} onClick={() => input.current?.click()}>{words.choose}</button>
        <button type="button" className="app-button" onClick={() => {
          setOpen(false); setFailed(undefined)
          // It may have been saved just before; the new version would show that.
          if (sending) { sending.abort(); onChanged?.() }
        }}>{words.cancel}</button>
      </div>
    </>}
    {(open || note) && <p role="status" className="app-note">{sending ? words.sending : note}</p>}
    {/* Only once the new version is the one on screen, for that is the one it shares. */}
    {waits && sharing?.ask && source.version === done && <button type="button" className="app-button" data-main onClick={() => { leave?.(); sharing.ask?.() }}>{words.share}</button>}
    {open && <p role="alert" className="app-problem">{failed === "kind" ? words.failed.kind(extension) : failed === "photo" ? `${photos.add.problem[why]} ${words.nothing}` : failed ? words.failed[failed] : ""}</p>}
  </div>
}
