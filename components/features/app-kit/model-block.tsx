"use client"

import { lazy, Suspense, useEffect, useRef, useState } from "react"
import { Maximize2, X } from "lucide-react"
import { Dialog } from "radix-ui"
import { modelPath, type ModelBlock } from "@/lib/pages/app-kit/check"
import { isVersionModel } from "@/lib/pages/version-files"
import { AttachedImage, useFileBytes } from "./attached-image"
import { scrollerOf, useAppKit } from "./context"
import { BlockTitle } from "./data-blocks"
import { useBackGesture } from "./back-gesture"
import { ReplaceFile } from "./replace-file"

const ModelDrawing = lazy(() => import("./model-drawing"))

/**
 * A 3D model over its picture. The viewer and the model load when the block
 * comes near the screen, and the picture stays when they cannot be shown.
 */
export function Model({ block, id }: { block: ModelBlock; id: string }) {
  const { files, lang, source, words: { model: words, file: fileWords, close } } = useAppKit()
  const frame = useRef<HTMLDivElement>(null)
  const [near, setNear] = useState(typeof IntersectionObserver === "undefined")
  const [seen, setSeen] = useState(near)
  const [ready, setReady] = useState(false), [failed, setFailed] = useState(false), [full, setFull] = useState(false)
  useEffect(() => {
    if (!frame.current || typeof IntersectionObserver === "undefined") return
    // Taken down again when it leaves: a phone can draw only a few models at once.
    const observer = new IntersectionObserver(entries => {
      const now = entries[entries.length - 1].isIntersecting
      setNear(now)
      if (now) setSeen(true); else setReady(false)
    }, { root: scrollerOf(frame.current), rootMargin: "200px" })
    observer.observe(frame.current)
    return () => observer.disconnect()
  }, [])
  const found = modelPath(block.file) ? files.get(block.file) : undefined
  const file = found && isVersionModel(found) ? found : undefined
  const { bytes, error } = useFileBytes(file, seen)
  const missing = !file || Boolean(error)
  const broken = missing || failed
  const close3d = () => setFull(false)
  return <section className="app-card" aria-labelledby={`${id}_title`}>
    <BlockTitle id={id} title={block.title} />
    <div ref={frame} className="app-model" data-bare={!block.image || undefined} data-state={broken ? "missing" : ready ? "ready" : "loading"} aria-busy={!broken && !ready && near && !full || undefined}>
      {block.image && <AttachedImage path={block.image.file} alt={block.image.alt ?? ""} />}
      {bytes && near && !broken && !full && <Suspense fallback={null}>
        <ModelDrawing bytes={bytes} title={block.title} inPage onReady={() => setReady(true)} onFailed={() => setFailed(true)}>
          <button type="button" aria-label={words.full} aria-haspopup="dialog" onClick={() => { setReady(false); setFull(true) }}><Maximize2 aria-hidden /></button>
        </ModelDrawing>
      </Suspense>}
    </div>
    <p role="status" className="app-note app-model-note">{broken ? `${missing ? words.missing : words.failed}${block.image ? ` ${words.picture}` : ""}` : ready ? words.hint : near && !full ? words.loading : ""}</p>
    {block.description && <p className="app-note">{block.description}</p>}
    {broken && file && !block.image && <button type="button" className="app-text-button" onClick={() => source.openFile(file, block.title)}>{fileWords.downloadFile}</button>}
    <ReplaceFile path={block.file} title={block.title} />
    {full && bytes && !broken && <Dialog.Root open onOpenChange={open => { if (!open) close3d() }}>
      <Dialog.Portal>
        <Dialog.Content className="app-zoom" lang={lang} aria-describedby={undefined} onCloseAutoFocus={event => { event.preventDefault(); frame.current?.querySelector<HTMLElement>("[tabindex]")?.focus() }}>
          <BackGesture onBack={close3d} />
          <div className="app-zoom-bar">
            <Dialog.Title className="app-zoom-title">{block.title}</Dialog.Title>
            <Dialog.Close aria-label={close}><X aria-hidden /></Dialog.Close>
          </div>
          <div className="app-model app-model-full">
            <Suspense fallback={null}><ModelDrawing bytes={bytes} title={block.title} inPage={false} onReady={() => {}} onFailed={() => setFailed(true)} /></Suspense>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>}
  </section>
}

function BackGesture({ onBack }: { onBack: () => void }) {
  useBackGesture(onBack)
  return null
}
