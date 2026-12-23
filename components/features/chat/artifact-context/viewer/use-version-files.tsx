"use client"
import { useEffect, useRef, useState, type RefObject, type ReactNode } from "react"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { CreateSurface, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { FilePreview } from "@/components/features/chat/files/file-preview"
import { FILE_BYTES_MESSAGE, FILE_OPEN_MESSAGE, FILE_REQUEST_MESSAGE, isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import { FILE_WORDS, type FileWords } from "@/lib/pages/file-words"
import { ArtifactRequestError, artifactDrawingUrl, artifactFileUrl, fetchArtifactBytes, fetchArtifactFile } from "../projects/client"

/** Which version's files a preview may show: exactly the listed ones, read with the viewer's own session. */
export interface VersionFilesSource { workspaceId: string; slug: string; version: number; files: VersionFile[] | undefined
  /** The server refused a listed file: the viewer may have lost access, so the owner of the preview reads the artifact again. */
  onRefused?: () => void }

const NO_FILES: VersionFile[] = []
const AT_ONCE = 4
const nameOf = (path: string) => path.split("/").pop() || path
const shownName = (file: VersionFile, pdf?: string) => pdf ? nameOf(file.path).replace(/\.[^.]*$/, "") + ".pdf" : nameOf(file.path)
const bytesUrl = (source: VersionFilesSource, file: VersionFile, pdf?: string) => pdf
  ? artifactDrawingUrl(source.workspaceId, source.slug, source.version, file.path, pdf) : artifactFileUrl(source.workspaceId, source.slug, source.version, file.sha256)

const scopeOf = (source: VersionFilesSource | undefined) => source ? JSON.stringify([source.workspaceId, source.slug, source.version]) : ""

/** Lost access looks like this; a file the storage lost does not. */
export const fileRefused = (error: unknown) => error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status) && error.code !== "artifact_file_missing"

/**
 * Opens one attached file: a PDF or a picture the server verified in a viewer,
 * everything else, HTML and SVG included, as a download. Render `viewer` where
 * the file was opened from. An App says what the file is called and in which
 * language; its readers are not told about versions and file names. For a
 * drawing it also gives the digest of the PDF the server made of it (`pdf`),
 * which is then what opens and what the window downloads.
 */
export function useFileViewer(source: VersionFilesSource | undefined, app?: { lang: string; words: FileWords }): { open: (file: VersionFile, signal?: AbortSignal, title?: string, pdf?: string) => void; failed: boolean; viewer: ReactNode } {
  const scope = scopeOf(source)
  const words = app?.words ?? FILE_WORDS
  const [opened, setOpened] = useState<{ scope: string; file: VersionFile; title?: string; pdf?: string } | null>(null)
  const [failed, setFailed] = useState<{ scope: string; name: string } | null>(null)
  const downloading = useRef(new Set<string>())

  const download = async (file: VersionFile, signal?: AbortSignal, title?: string, pdf?: string) => {
    const id = `${scope}:${pdf ?? file.sha256}`
    if (!source || downloading.current.has(id)) return
    downloading.current.add(id)
    setFailed(null)
    try {
      const bytes = await (pdf ? fetchArtifactBytes(bytesUrl(source, file, pdf), signal) : fetchArtifactFile(source.workspaceId, source.slug, source.version, file.sha256, signal))
      // Always a download, never a page of ours: the type the author chose is not used.
      const url = URL.createObjectURL(new Blob([bytes], { type: "application/octet-stream" }))
      const link = document.createElement("a")
      link.href = url; link.download = shownName(file, pdf); link.click()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
    } catch (error) {
      if (signal?.aborted) return
      setFailed({ scope, name: title ?? nameOf(file.path) })
      if (fileRefused(error)) source.onRefused?.()
    } finally { downloading.current.delete(id) }
  }
  const open = (file: VersionFile, signal?: AbortSignal, title?: string, pdf?: string) => {
    // The file viewer does not draw GIF.
    if (pdf || file.inline && file.media_type !== "image/gif" && (file.media_type === "application/pdf" || isVersionImage(file))) setOpened({ scope, file, title, pdf })
    else void download(file, signal, title)
  }

  const { file, title, pdf } = opened?.scope === scope ? opened : { file: null, title: undefined, pdf: undefined }
  return { open, failed: failed?.scope === scope, viewer: <>
    {failed?.scope === scope && <p role="alert" className="absolute inset-x-3 bottom-3 z-10 rounded-md border bg-background px-3 py-2 text-sm">{words.notDownloaded(failed.name)}</p>}
    {file && source && <CreateSurface open size="xl" phoneHeight="full" restoreOpenerFocus onOpenChange={open => { if (!open) setOpened(null) }} className="h-[85dvh] sm:max-h-[85dvh]">
      {/* The window is outside the App in the document, so it names the language itself. */}
      <div lang={app?.lang} className="contents">
      <CreateSurfaceHeader title={title ?? <span title={file.path}>{nameOf(file.path)}</span>} description={title ? undefined : `A file of version ${source.version}`} onClose={() => setOpened(null)} closeLabel={words.close}
        meta={<Button type="button" variant="ghost" size="sm" className="coarse:min-h-[44px]" onClick={() => void download(file, undefined, title, pdf)}><Download aria-hidden className="size-4" />{words.download}</Button>} />
      <div className="min-h-0 flex-1"><FilePreview url={bytesUrl(source, file, pdf)} name={shownName(file, pdf)} title={title} words={words} onClose={() => setOpened(null)} showHeader={false} /></div>
      </div>
    </CreateSurface>}
  </> }
}

/**
 * The host's half of the attached-files bridge. The frame sends a path and
 * nothing else; a path outside this version's list is ignored. Returns the
 * viewer for an opened file, to render next to the frame.
 */
export function useVersionFiles(frame: RefObject<HTMLIFrameElement | null>, source: VersionFilesSource | undefined, selecting: boolean): { files: VersionFile[]; viewer: ReactNode } {
  const scope = scopeOf(source)
  const fileViewer = useFileViewer(source)
  const [unloaded, setUnloaded] = useState<{ scope: string; files: VersionFile[] }>({ scope: "", files: [] })
  const request = useRef<(files: VersionFile[]) => void>(() => {})
  const latest = useRef({ source, selecting, open: fileViewer.open })
  useEffect(() => { latest.current = { source, selecting, open: fileViewer.open } })

  useEffect(() => {
    if (!scope) return
    const controller = new AbortController()
    const { signal } = controller
    const waiting: VersionFile[] = []
    let running = 0
    const next = () => {
      const from = latest.current.source
      if (signal.aborted || !from || running >= AT_ONCE) return
      const file = waiting.shift()
      if (!file) return
      running++
      const answer = (bytes?: ArrayBuffer) => { if (!signal.aborted) frame.current?.contentWindow?.postMessage({ type: FILE_BYTES_MESSAGE, path: file.path, ...(bytes ? { bytes, media_type: file.media_type } : {}) }, "*", bytes ? [bytes] : []) }
      void fetchArtifactFile(from.workspaceId, from.slug, from.version, file.sha256, signal).then(answer, error => {
        answer()
        if (signal.aborted) return
        setUnloaded(old => ({ scope, files: [...(old.scope === scope ? old.files.filter(item => item !== file) : []), file] }))
        if (fileRefused(error)) from.onRefused?.()
      }).finally(() => { running--; next() })
    }
    request.current = files => { for (const file of files) if (!waiting.includes(file)) { waiting.push(file); next() } }
    const receive = (event: MessageEvent) => {
      const window = frame.current?.contentWindow
      if (!window || event.source !== window) return
      const message = event.data as { type?: unknown; path?: unknown } | null
      if (!message || typeof message !== "object" || typeof message.path !== "string") return
      const file = latest.current.source?.files?.find(item => item.path === message.path)
      if (!file) return
      if (message.type === FILE_REQUEST_MESSAGE) {
        if (isVersionImage(file)) request.current([file])
      } else if (message.type === FILE_OPEN_MESSAGE && !latest.current.selecting) {
        latest.current.open(file, signal)
      }
    }
    window.addEventListener("message", receive)
    return () => { controller.abort(); window.removeEventListener("message", receive) }
  }, [scope, frame])

  const missing = unloaded.scope === scope ? unloaded.files : []
  const clear = () => setUnloaded({ scope, files: [] })
  const viewer = <>
    {missing.length > 0 && !fileViewer.failed && <div role="alert" className="absolute inset-x-3 bottom-3 z-10 flex flex-wrap items-center gap-2 rounded-md border bg-background px-3 py-2 text-sm">
      <span className="min-w-0 flex-1">{missing.length === 1 ? `${nameOf(missing[0].path)} could not be loaded.` : `${missing.length} images could not be loaded.`}</span>
      <Button type="button" variant="outline" size="sm" className="coarse:min-h-[44px]" onClick={() => { clear(); request.current(missing) }}>Try again</Button>
      <Button type="button" variant="ghost" size="sm" className="coarse:min-h-[44px]" onClick={clear}>Dismiss</Button>
    </div>}
    {fileViewer.viewer}
  </>
  return { files: source?.files ?? NO_FILES, viewer }
}
