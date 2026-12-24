'use client'

import { useEffect, useState } from 'react'
import { ArrowLeft, Download } from 'lucide-react'
import { AuthenticatedDownload } from "./authenticated-download"
import { Button } from '@/components/ui/button'
import { FILE_WORDS, type FileWords } from '@/lib/pages/file-words'
import { PreviewTooLargeError, previewMime, readPreviewBytes } from './file-preview-data'
import { PdfCanvas } from './pdf-canvas'

type FilePreviewProps = { url: string; name: string; onClose: () => void; showHeader?: boolean; bytes?: Uint8Array<ArrayBuffer>
  /** What people call the file; its name when there is nothing better. */
  title?: string; words?: FileWords }
type Loaded = { bytes: Uint8Array<ArrayBuffer>; mime: ReturnType<typeof previewMime>; blobUrl?: string }

export function FilePreview({ url, name, onClose, showHeader = true, bytes, title = name, words = FILE_WORDS }: FilePreviewProps) {
  // Keying this boundary also protects callers that reuse the panel across files.
  return <PreviewContent key={url} url={url} name={name} onClose={onClose} showHeader={showHeader} bytes={bytes} title={title} words={words} />
}

function PreviewContent({ url, name, onClose, showHeader, bytes: sourceBytes, title, words }: FilePreviewProps & { title: string; words: FileWords }) {
  const [loaded, setLoaded] = useState<Loaded | null>(null)
  const [failed, setFailed] = useState<{ reason: string; tooLarge?: boolean; picture?: boolean } | null>(null)
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    const controller = new AbortController()
    let objectUrl: string | undefined
    void (sourceBytes ? Promise.resolve(sourceBytes) : readPreviewBytes(url, controller.signal)).then(bytes => {
      if (controller.signal.aborted) return
      const mime = previewMime(bytes)
      if (mime?.startsWith('image/')) {
        objectUrl = URL.createObjectURL(new Blob([bytes], { type: mime }))
      }
      setLoaded({ bytes, mime, blobUrl: objectUrl })
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setFailed({ reason: cause instanceof Error ? cause.message : '', tooLarge: cause instanceof PreviewTooLargeError })
    })
    return () => { controller.abort(); if (objectUrl) URL.revokeObjectURL(objectUrl) }
  }, [url, attempt, sourceBytes])

  function download() {
    if (!loaded) return
    // Force a download MIME even for unrecognized HTML/SVG content.
    const downloadUrl = URL.createObjectURL(new Blob([loaded.bytes], { type: 'application/octet-stream' }))
    const link = document.createElement('a')
    link.href = downloadUrl; link.download = name; link.click()
    // Browsers consume the object URL asynchronously after the click.
    setTimeout(() => URL.revokeObjectURL(downloadUrl), 1000)
  }
  const safeDownload = url.startsWith('/api/') && !url.includes('\\')
  return <section aria-label={words.preview(title)} className="flex h-full min-h-0 min-w-0 flex-col">
    {showHeader && <header className="flex shrink-0 items-center gap-2 border-b p-2">
      <Button variant="ghost" size="icon" aria-label="Back to files" onClick={onClose}><ArrowLeft className="size-4" /></Button>
      <span className="min-w-0 flex-1 truncate text-sm" title={name}>{name}</span>
      <Button variant="ghost" size="icon" aria-label="Download file" disabled={!loaded} onClick={download}><Download className="size-4" /></Button>
    </header>}
    {!loaded && !failed && <p role="status" className="p-4 text-sm text-muted-foreground">{words.loading}</p>}
    {failed && <div className="space-y-3 p-4 text-sm"><p role="alert">{failed.picture ? words.badPicture : words.notLoaded(failed.reason, failed.tooLarge === true)}</p><Button variant="outline" onClick={() => { setFailed(null); setLoaded(null); setAttempt(n => n + 1) }}>{words.retry}</Button>
      {safeDownload && <p><AuthenticatedDownload className="underline" href={url} download={name}>{words.downloadFile}</AuthenticatedDownload></p>}
    </div>}
    {loaded?.mime?.startsWith('image/') && <div className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-3">
      {/* Blob URL contains only signature-checked raster bytes, never SVG/HTML. */}
      <img src={loaded.blobUrl} alt={title} className="max-h-full max-w-full object-contain" onError={() => setFailed({ reason: '', picture: true })} />
    </div>}
    {loaded?.mime === 'application/pdf' && <PdfCanvas key={attempt} bytes={loaded.bytes} words={words} />}
    {loaded && !loaded.mime && <p className="p-4 text-sm text-muted-foreground">{words.noPreview(name)}</p>}
  </section>
}

/** What to say when a file has no preview here, by what the file is. */
export const noPreviewText = FILE_WORDS.noPreview
