"use client"
import { useEffect, useRef, useState, type RefObject, type ReactNode } from "react"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { FilePreview } from "@/components/features/chat/files/file-preview"
import { FILE_BYTES_MESSAGE, FILE_OPEN_MESSAGE, FILE_REQUEST_MESSAGE, isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import { ArtifactRequestError, artifactFileUrl, fetchArtifactFile } from "../projects/client"

/** Which version's files a preview may show: exactly the listed ones, read with the viewer's own session. */
export interface VersionFilesSource { workspaceId: string; slug: string; version: number; files: VersionFile[] | undefined
  /** The server refused a listed file: the viewer may have lost access, so the owner of the preview reads the artifact again. */
  onRefused?: () => void }

const NO_FILES: VersionFile[] = []
const AT_ONCE = 4
const nameOf = (path: string) => path.split("/").pop() || path

/** Lost access looks like this; a file the storage lost does not. */
const refused = (error: unknown) => error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status) && error.code !== "artifact_file_missing"

/**
 * The host's half of the attached-files bridge. The frame sends a path and
 * nothing else; a path outside this version's list is ignored. Returns the
 * viewer for an opened file, to render next to the frame.
 */
export function useVersionFiles(frame: RefObject<HTMLIFrameElement | null>, source: VersionFilesSource | undefined, selecting: boolean): { files: VersionFile[]; viewer: ReactNode } {
  const scope = source ? JSON.stringify([source.workspaceId, source.slug, source.version]) : ""
  const [opened, setOpened] = useState<{ scope: string; file: VersionFile } | null>(null)
  const [failed, setFailed] = useState<{ scope: string; name: string } | null>(null)
  const [unloaded, setUnloaded] = useState<{ scope: string; files: VersionFile[] }>({ scope: "", files: [] })
  const downloading = useRef(new Set<string>())
  const request = useRef<(files: VersionFile[]) => void>(() => {})
  const latest = useRef({ source, selecting })
  useEffect(() => { latest.current = { source, selecting } })

  const download = async (file: VersionFile, signal?: AbortSignal) => {
    const from = latest.current.source
    const id = `${scope}:${file.sha256}`
    if (!from || downloading.current.has(id)) return
    downloading.current.add(id)
    setFailed(null)
    try {
      const bytes = await fetchArtifactFile(from.workspaceId, from.slug, from.version, file.sha256, signal)
      // Always a download, never a page of ours: the type the author chose is not used.
      const url = URL.createObjectURL(new Blob([bytes], { type: "application/octet-stream" }))
      const link = document.createElement("a")
      link.href = url; link.download = nameOf(file.path); link.click()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
    } catch (error) {
      if (signal?.aborted) return
      setFailed({ scope, name: nameOf(file.path) })
      if (refused(error)) from.onRefused?.()
    } finally { downloading.current.delete(id) }
  }
  const save = useRef(download)
  useEffect(() => { save.current = download })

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
        if (refused(error)) from.onRefused?.()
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
        // The file viewer does not draw GIF.
        if (file.inline && file.media_type !== "image/gif" && (file.media_type === "application/pdf" || isVersionImage(file))) setOpened({ scope, file })
        else void save.current(file, signal)
      }
    }
    window.addEventListener("message", receive)
    return () => { controller.abort(); window.removeEventListener("message", receive) }
  }, [scope, frame])

  const file = opened?.scope === scope ? opened.file : null
  const missing = unloaded.scope === scope ? unloaded.files : []
  const clear = () => setUnloaded({ scope, files: [] })
  const viewer = <>
    {missing.length > 0 && failed?.scope !== scope && <div role="alert" className="absolute inset-x-3 bottom-3 z-10 flex flex-wrap items-center gap-2 rounded-md border bg-background px-3 py-2 text-sm">
      <span className="min-w-0 flex-1">{missing.length === 1 ? `${nameOf(missing[0].path)} could not be loaded.` : `${missing.length} images could not be loaded.`}</span>
      <Button type="button" variant="outline" size="sm" className="coarse:min-h-[44px]" onClick={() => { clear(); request.current(missing) }}>Try again</Button>
      <Button type="button" variant="ghost" size="sm" className="coarse:min-h-[44px]" onClick={clear}>Dismiss</Button>
    </div>}
    {failed?.scope === scope && <p role="alert" className="absolute inset-x-3 bottom-3 z-10 rounded-md border bg-background px-3 py-2 text-sm">{failed.name} could not be downloaded. Select its link to try again.</p>}
    {file && source && <Dialog open onOpenChange={open => { if (!open) setOpened(null) }}>
      <DialogContent className="flex h-[85dvh] max-w-[min(96vw,64rem)] flex-col gap-0 overflow-hidden p-0 sm:max-w-[min(96vw,64rem)]">
        <DialogHeader className="flex-row items-center gap-2 border-b py-2 pl-4 pr-12">
          <DialogTitle className="min-w-0 flex-1 truncate text-sm" title={file.path}>{nameOf(file.path)}</DialogTitle>
          <DialogDescription className="sr-only">A file of version {source.version}</DialogDescription>
          <Button type="button" variant="ghost" size="sm" onClick={() => void download(file)}><Download aria-hidden className="size-4" />Download</Button>
        </DialogHeader>
        <div className="min-h-0 flex-1"><FilePreview url={artifactFileUrl(source.workspaceId, source.slug, source.version, file.sha256)} name={nameOf(file.path)} onClose={() => setOpened(null)} showHeader={false} /></div>
      </DialogContent>
    </Dialog>}
  </>
  return { files: source?.files ?? NO_FILES, viewer }
}
