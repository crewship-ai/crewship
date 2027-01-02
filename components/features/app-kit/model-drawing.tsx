"use client"

import { useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react"
import { RotateCcw, RotateCw, ScanEye, ZoomIn, ZoomOut } from "lucide-react"
import { drawModel, type ModelScene } from "@/lib/pages/app-kit/model-scene"
import { useAppKit } from "./context"

/**
 * The model itself with its controls. Everything a finger or a mouse does has a
 * button and a key too. `children` are more buttons.
 */
export default function ModelDrawing({ bytes, title, inPage, onReady, onFailed, children }: { bytes: ArrayBuffer; title: string; inPage: boolean; onReady: () => void; onFailed: () => void; children?: ReactNode }) {
  const { words: { model: words } } = useAppKit()
  const host = useRef<HTMLDivElement>(null)
  const [scene, setScene] = useState<ModelScene>()
  const tell = useRef({ onReady, onFailed })
  useEffect(() => { tell.current = { onReady, onFailed } })
  useEffect(() => {
    if (!host.current) return
    const stop = new AbortController()
    let drawn: ModelScene | undefined
    drawModel(host.current, bytes, { inPage, signal: stop.signal, onLost: () => { if (!stop.signal.aborted) tell.current.onFailed() } }).then(next => {
      if (stop.signal.aborted) return next.dispose()
      drawn = next
      setScene(next)
      tell.current.onReady()
    }).catch(() => { if (!stop.signal.aborted) tell.current.onFailed() })
    return () => { stop.abort(); drawn?.dispose(); setScene(undefined) }
  }, [bytes, inPage])

  const keys: Record<string, () => void> = scene ? {
    ArrowLeft: () => scene.turn(-1 / 24, 0), ArrowRight: () => scene.turn(1 / 24, 0), ArrowUp: () => scene.turn(0, -1 / 24), ArrowDown: () => scene.turn(0, 1 / 24),
    "+": () => scene.move(0.8), "=": () => scene.move(0.8), "-": () => scene.move(1.25), Home: scene.reset,
  } : {}
  const press = (event: KeyboardEvent) => {
    if (event.ctrlKey || event.metaKey || event.altKey || !Object.hasOwn(keys, event.key)) return
    event.preventDefault()
    keys[event.key]()
  }
  return <>
    <div ref={host} className="app-model-canvas" role="application" aria-label={words.name(title)} aria-description={words.help} tabIndex={0} onKeyDown={press} />
    {scene && <div className="app-model-buttons" role="group" aria-label={words.controls}>
      <button type="button" aria-label={words.left} onClick={() => scene.turn(-1 / 12, 0)}><RotateCcw aria-hidden /></button>
      <button type="button" aria-label={words.right} onClick={() => scene.turn(1 / 12, 0)}><RotateCw aria-hidden /></button>
      <button type="button" aria-label={words.closer} onClick={() => scene.move(0.8)}><ZoomIn aria-hidden /></button>
      <button type="button" aria-label={words.farther} onClick={() => scene.move(1.25)}><ZoomOut aria-hidden /></button>
      <button type="button" aria-label={words.reset} onClick={scene.reset}><ScanEye aria-hidden /></button>
      {children}
    </div>}
  </>
}
