"use client"

import { useEffect, useRef, useState, type ReactNode } from "react"
import { MAX_SCREENS, type App, type AppScreen } from "@/lib/pages/app-kit/check"
import { filePlace, savedNote, titleOf } from "@/lib/pages/app-kit/file-places"
import { WORDS } from "@/lib/pages/app-kit/language"
import type { PhotoProblem } from "@/lib/pages/app-kit/photo-queue"
import { isPicture } from "@/lib/pages/app-kit/is-picture"
import { WRITERS } from "@/lib/pages/app-kit/values"
import type { AddedFile, AppKitAccess, AppKitSharing, AppSource, Replaced } from "./context"

interface Adding {
  /** The App and the screen it was begun on. */
  place: string; screen: string
  file?: File; title: string
  sending?: AbortController
  /** What was sent last. */
  sent?: AddedFile
  failed?: "name" | Extract<Replaced, { failed: string }>["failed"]
  /** What is wrong with the picture. */
  why?: PhotoProblem
  /** `opens` is a screen that is new with this version. */
  done?: { version: number; clients?: boolean; opens?: string; model?: string }
}

/** What is drawn on a screen, and behind which block; null is the end of the screen. */
export interface AddFile { after: string | null; view: ReactNode }

/**
 * Adds a file from this device to the App together with the block that shows
 * it. The state lives beside the App and not in a block: the button moves
 * behind the new block, and a newer version must not take what was chosen.
 */
export function useAddFile({ app, source, access, onChanged, onScreen, sharing }: { app: App; source: AppSource; access?: AppKitAccess; onChanged?: () => void; onScreen: (id: string) => void; sharing?: AppKitSharing }): (screen: AppScreen) => AddFile | undefined {
  const [state, setState] = useState<Adding>()
  const now = state?.place === source.place ? state : undefined
  const going = state?.sending
  useEffect(() => () => going?.abort(), [going])
  const { actions } = source, words = WORDS[app.lang].addFile, may = Boolean(access?.remove)
  /** Changes only what this person still has open. */
  const change = (more: Partial<Adding>) => setState(before => before?.place === source.place ? { ...before, ...more } : before)

  const send = async (after: string | null) => {
    if (!actions || !now?.file || now.sending || !may) return
    const title = now.title.trim()
    if (!title) { change({ failed: "name" }); return }
    const controller = new AbortController()
    // Perhaps saved already: the version on screen can even be the one it made.
    const add = now.failed === "unknown" && now.sent ? now.sent : { version: source.version, show: { title, ...(after && { after }) } }
    change({ sending: controller, sent: add, failed: undefined })
    const saved = await actions.addFile(add, words.of(title), now.file, controller.signal)
    if (controller.signal.aborted) return
    if ("version" in saved) {
      change({ sending: undefined, file: undefined, title: "", screen: saved.screen ?? now.screen, done: { version: saved.version, clients: saved.clients, model: saved.model, ...(saved.screen !== now.screen && { opens: saved.screen }) } })
      onChanged?.()
    } else change({ sending: undefined, failed: saved.failed, why: saved.failed === "photo" ? saved.why : undefined })
  }

  // A first document can open a new screen; it is there with the new version.
  const target = now?.done?.version === source.version ? now.done.opens : undefined
  const show = useRef(onScreen)
  useEffect(() => { show.current = onScreen })
  useEffect(() => { if (target) show.current(target) }, [target])

  return screen => {
    const after = filePlace(app, screen)
    if (!actions || after === undefined && now?.screen !== screen.id || !may && now?.screen !== screen.id) return undefined
    const mine = now?.screen === screen.id ? now : undefined
    return { after: after ?? null, view: <AddFileView key={screen.id} {...{ words, may }} problems={WORDS[app.lang].photos.add.problem} mine={mine?.failed === "changed" && mine.sent?.version !== source.version ? { ...mine, failed: undefined } : mine} size={WRITERS[app.lang].size} starts={after === null && app.screens.length < MAX_SCREENS}
      waits={Boolean(mine?.done && mine.done.version > (sharing?.version ?? 0))} ask={mine?.done?.version === source.version ? sharing?.ask : undefined}
      onFile={file => { going?.abort(); setState({ place: source.place, screen: screen.id, file, title: titleOf(file.name) }) }}
      onTitle={title => change({ title, failed: undefined })} onSend={() => void send(after ?? null)} onRead={() => onChanged?.()}
      onCancel={() => {
        setState(undefined)
        // It may have been saved just before; the new version would show that.
        if (going) { going.abort(); onChanged?.() }
      }} /> }
  }
}

function AddFileView({ words, problems, mine, may, size, starts, waits, ask, onFile, onTitle, onSend, onRead, onCancel }: {
  words: (typeof WORDS)["en"]["addFile"]; problems: Record<PhotoProblem, string>; mine?: Adding; may: boolean; size: (bytes: number) => string
  /** The file is the first one and gets a screen of its own. */
  starts: boolean
  waits: boolean; ask?: () => void
  onFile: (file: File) => void; onTitle: (title: string) => void; onSend: () => void; onRead: () => void; onCancel: () => void
}) {
  const input = useRef<HTMLInputElement>(null)
  const file = mine?.file, sending = Boolean(mine?.sending), failed = mine?.failed, picture = Boolean(file && isPicture(file))
  const flat = mine?.done?.model
  const note = [savedNote(words, waits, Boolean(mine?.done), mine?.done?.clients), flat && `${words.flat.is} ${words.flat.why[flat as keyof typeof words.flat.why] ?? words.flat.why.extension}`].filter(Boolean).join(" ")
  return <div className="app-replace app-add-file">
    <input ref={input} type="file" hidden aria-label={words.open} onChange={event => {
      const chosen = event.target.files?.[0]
      // The same file can be chosen again after a failure.
      event.target.value = ""
      if (chosen) onFile(chosen)
    }} />
    {!file ? may && <button type="button" className="app-text-button" onClick={() => input.current?.click()}>{words.open}</button>
      : <form className="app-form" aria-label={words.open} noValidate onSubmit={event => { event.preventDefault(); onSend() }}>
        <p className="app-file-chosen">{file.name} · {size(file.size)}</p>
        <div className="app-field">
          <label htmlFor="app-add-file-name">{picture ? words.describe : words.name}</label>
          <input id="app-add-file-name" autoFocus maxLength={120} value={mine?.title ?? ""} readOnly={sending} aria-invalid={failed === "name" || undefined} onChange={event => onTitle(event.target.value)} />
        </div>
        <p className="app-note">{picture ? words.picture : words.note}{starts && ` ${words.starts}`}</p>
        <div className="app-replace-buttons">
          {failed === "changed" && <button type="button" className="app-button" onClick={onRead}>{words.read}</button>}
          <button type="submit" className="app-button" data-main disabled={sending || !may}>{words.add}</button>
          <button type="button" className="app-button" disabled={sending} onClick={() => input.current?.click()}>{words.other}</button>
          <button type="button" className="app-button" onClick={onCancel}>{words.cancel}</button>
        </div>
      </form>}
    {/* There before anything is said, or a screen reader would miss the first words. */}
    {(file || note) && <p role="status" className="app-note">{sending ? words.sending : note}</p>}
    {waits && ask && <button type="button" className="app-button" data-main onClick={ask}>{words.share}</button>}
    {file && <p role="alert" className="app-problem">{failed === "photo" ? `${problems[mine?.why ?? "other"]} ${words.nothing}` : failed === "name" && picture ? words.describeFirst : failed ? words.failed[failed] : ""}</p>}
  </div>
}
