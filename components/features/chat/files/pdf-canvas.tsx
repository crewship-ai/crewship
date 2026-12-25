'use client'

import { useEffect, useRef, useState } from 'react'
import type { PDFDocumentProxy, RenderTask } from 'pdfjs-dist'
import { ChevronLeft, ChevronRight, Minus, Plus } from 'lucide-react'
import { Button } from '@/components/ui/button'
import type { FileWords } from '@/lib/pages/file-words'

/**
 * Every page of a PDF, one at a time. `assets` is where the parts of PDF.js are served. Other bytes, as of a newer
 * version, keep the page and the zoom. `onFailed` is told when the PDF can't be shown.
 */
export function PdfCanvas({ bytes, words, assets = '/pdfjs/', onFailed, onRendered }: { bytes: Uint8Array<ArrayBuffer>; words: FileWords; assets?: string; onRendered?: () => void; onFailed?: () => void }) {
  const [attempt, setAttempt] = useState(0)
  return <PdfDocument key={attempt} bytes={bytes} words={words} assets={assets} onRendered={onRendered} onFailed={onFailed} onRetry={() => setAttempt(n => n + 1)} />
}

function PdfDocument({ bytes, words: { pdf: words }, assets, onRendered, onFailed, onRetry }: { bytes: Uint8Array<ArrayBuffer>; words: FileWords; assets: string; onRendered?: () => void; onFailed?: () => void; onRetry: () => void }) {
  const [loaded, setLoaded] = useState<{ pdf: PDFDocumentProxy; bytes: typeof bytes }>()
  const pdf = loaded?.pdf
  const [page, setPage] = useState(1)
  const [painted, setPainted] = useState<{ page: number; pages: number; zoom: number }>()
  const [zoom, setZoom] = useState(1)
  const [error, setError] = useState<keyof FileWords['pdf']['failed'] | ''>('')
  const [rendering, setRendering] = useState(true)
  const [availableWidth, setAvailableWidth] = useState(400)
  const surface = useRef<HTMLDivElement>(null)
  const rendered = useRef(onRendered)
  useEffect(() => { rendered.current = onRendered })
  const container = useRef<HTMLDivElement>(null)
  const failed = useRef(onFailed)
  useEffect(() => { failed.current = onFailed })
  useEffect(() => { if (error) failed.current?.() }, [error])
  useEffect(() => {
    if (!container.current || typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(entries => {
      const width = entries[0]?.contentRect.width
      if (width && width > 0) setAvailableWidth(width)
    })
    observer.observe(container.current)
    return () => observer.disconnect()
  }, [])
  useEffect(() => {
    let disposed = false
    let task: ReturnType<typeof import('pdfjs-dist').getDocument> | undefined
    void import('pdfjs-dist').then(lib => {
      if (disposed) return
      lib.GlobalWorkerOptions.workerSrc = `${assets}pdf.worker.min.mjs`
      task = lib.getDocument({ data: bytes.slice(), cMapUrl: `${assets}cmaps/`, cMapPacked: true,
        standardFontDataUrl: `${assets}standard_fonts/`, wasmUrl: `${assets}wasm/`,
        enableXfa: false, maxImageSize: 16_777_216, canvasMaxAreaInBytes: 64 * 1024 * 1024 })
      task.onPassword = () => {
        if (!disposed) setError('locked')
        void task?.destroy()
      }
      return task.promise.then(document => { if (disposed) return; setPage(shown => Math.min(shown, document.numPages)); setLoaded({ pdf: document, bytes }) })
    }).catch(() => { if (!disposed) setError(previous => previous || 'damaged') })
    return () => { disposed = true; void task?.destroy() }
  }, [bytes, assets])
  useEffect(() => {
    if (!pdf || loaded?.bytes !== bytes) return
    let disposed = false
    let task: RenderTask | undefined
    void pdf.getPage(page).then(documentPage => {
      if (disposed || !surface.current) return
      const base = documentPage.getViewport({ scale: 1 })
      const fit = Math.min(1.5, Math.max(200, availableWidth - 24) / base.width)
      const viewport = documentPage.getViewport({ scale: fit * zoom })
      // Bound raster allocation even for malicious PDF page dimensions.
      const ratio = Math.min(window.devicePixelRatio || 1, 2, Math.sqrt(16_777_216 / (viewport.width * viewport.height)))
      // Resizing clears a canvas. Keep the last complete page visible while PDF.js draws.
      const target = document.createElement('canvas')
      target.className = 'mx-auto bg-white'
      target.setAttribute('aria-label', words.canvas(page))
      target.width = Math.max(1, Math.floor(viewport.width * ratio))
      target.height = Math.max(1, Math.floor(viewport.height * ratio))
      target.style.width = `${viewport.width}px`; target.style.height = `${viewport.height}px`
      task = documentPage.render({ canvas: target, viewport, transform: [ratio, 0, 0, ratio, 0, 0] })
      return task.promise.then(() => {
        if (disposed || !surface.current) return
        surface.current.replaceChildren(target)
        setPainted({ page, pages: pdf.numPages, zoom })
        setRendering(false)
        rendered.current?.()
      })
    }).catch(() => { if (!disposed) { setError('page'); setRendering(false) } })
    return () => { disposed = true; task?.cancel() }
  }, [pdf, loaded, bytes, page, zoom, availableWidth, words])
  const changePage = (next: number) => { setRendering(true); setPage(next) }
  const changeZoom = (next: number) => { setRendering(true); setZoom(next) }
  return <div className="flex min-h-0 flex-1 flex-col">
    {pdf && painted && <div className="flex flex-wrap items-center justify-center gap-1 border-b border-border bg-card p-2">
      {/* Signs, not words: with words the row does not fit a phone. */}
      {painted.pages > 1 && <>
        <Button variant="ghost" size="icon" aria-label={words.previous} title={words.previous} disabled={page <= 1} onClick={() => changePage(page - 1)}><ChevronLeft className="size-4" /></Button>
        <span className="text-xs" aria-live="polite">{words.page(painted.page, painted.pages)}</span>
        <Button variant="ghost" size="icon" aria-label={words.next} title={words.next} disabled={page >= pdf.numPages} onClick={() => changePage(page + 1)}><ChevronRight className="size-4" /></Button>
      </>}
      <Button variant="ghost" size="icon" aria-label={words.out} disabled={zoom <= .5} onClick={() => changeZoom(Math.max(.5, zoom - .25))}><Minus className="size-4" /></Button>
      <span className="text-xs">{Math.round(painted.zoom * 100)}%</span>
      <Button variant="ghost" size="icon" aria-label={words.in} disabled={zoom >= 3} onClick={() => changeZoom(Math.min(3, zoom + .25))}><Plus className="size-4" /></Button>
    </div>}
    {error && <div className="p-4 text-sm"><p role="alert">{words.failed[error]}</p><Button variant="outline" onClick={onRetry}>{words.retry}</Button></div>}
    {!error && rendering && <p role="status" className="p-2 text-xs text-muted-foreground">{words.rendering}</p>}
    <div ref={container} className="min-h-0 flex-1 overflow-auto p-3"><div ref={surface} /></div>
  </div>
}
