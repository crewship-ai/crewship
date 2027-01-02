import { lazy, Suspense, useEffect, useRef, useState } from "react"
import { Download, X } from "lucide-react"
import { Dialog } from "radix-ui"
import { useBackGesture } from "@/components/features/app-kit/back-gesture"
import { WORDS, type AppLanguage } from "@/lib/pages/app-kit/language"
import { isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import { keep, nameOf } from "./keep-file"

const PdfCanvas = lazy(() => import("@/components/features/chat/files/pdf-canvas").then(({ PdfCanvas }) => ({ default: PdfCanvas })))

/** The window of an opened file, fetched when the first one is opened. */
export function FileWindow({ file, title, read, lang, assets, onClose }: { file: VersionFile; title: string; read: (file: VersionFile, signal: AbortSignal) => Promise<ArrayBuffer>; lang: AppLanguage; assets: string; onClose: () => void }) {
  const words = WORDS[lang].file
  const [attempt, setAttempt] = useState(0)
  const [state, setState] = useState<{ bytes?: ArrayBuffer; url?: string; failed?: "read" | "picture" }>({})
  const opener = useRef(document.activeElement)
  const latest = useRef(read)
  useEffect(() => { latest.current = read })
  useBackGesture(onClose)
  useEffect(() => {
    const stop = new AbortController()
    let url: string | undefined
    setState({})
    latest.current(file, stop.signal).then(bytes => {
      if (stop.signal.aborted) return
      if (isVersionImage(file)) url = URL.createObjectURL(new Blob([bytes], { type: file.media_type }))
      setState({ bytes, url })
    }).catch(() => { if (!stop.signal.aborted) setState({ failed: "read" }) })
    return () => { stop.abort(); if (url) URL.revokeObjectURL(url) }
  }, [file, attempt])
  const { bytes, url, failed } = state
  return <Dialog.Root open onOpenChange={open => { if (!open) onClose() }}>
    <Dialog.Portal>
      <Dialog.Content className="app-zoom" lang={lang} aria-describedby={undefined} onCloseAutoFocus={event => { event.preventDefault(); if (opener.current instanceof HTMLElement) opener.current.focus() }}>
        <div className="app-zoom-bar">
          <Dialog.Title className="app-zoom-title">{title}</Dialog.Title>
          <button type="button" aria-label={words.downloadFile} aria-disabled={!bytes} onClick={() => { if (bytes) keep(bytes, nameOf(file.path)) }}><Download aria-hidden /></button>
          <Dialog.Close aria-label={words.close}><X aria-hidden /></Dialog.Close>
        </div>
        {failed ? <div className="client-file-failed"><p role="alert">{failed === "picture" ? words.badPicture : words.notLoaded("", false)}</p>
          {failed === "read" && <button type="button" className="client-file-again" onClick={() => setAttempt(count => count + 1)}>{words.retry}</button>}</div>
          : url ? <div className="app-zoom-picture"><img src={url} alt={title} onError={() => setState({ bytes, failed: "picture" })} /></div>
          : bytes ? <div className="client-pdf"><Suspense fallback={<p role="status">{words.loading}</p>}><PdfCanvas bytes={new Uint8Array(bytes)} words={words} assets={assets} /></Suspense></div>
          : <p role="status" className="client-file-failed">{words.loading}</p>}
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}
