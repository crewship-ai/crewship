"use client"

import { useEffect, useRef, useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { Download } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { useSessionSafe } from "@/hooks/use-auth"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { attachCopyToChat } from "@/lib/crew-files/attach-copy"
import { chatCraftApp } from "@/lib/crew-files/chat-document"
import type { ChatAttachment } from "@/lib/crew-files/origins"
import { fileKindIcon } from "@/components/features/crew-files/file-kind"
import { artifactDownloadUrl } from "../../artifact/artifact-file-io"
import { isClientArtifactPath, isRunOutputPath } from "../../artifact/artifact-scope"
import { isRunFileEvent } from "../../artifact/inline-run-images"
import { useChatAgent } from "../../chat-agent-context"
import type { FileEntry } from "../../chat-tree-row"
import { AuthenticatedDownload } from "../../files/authenticated-download"
import { relativeToAgent } from "../../files/file-scope"
import { useSheetPanel } from "../../artifact-context/sheet/sheet-panel-context"
import { takeLiveRun } from "./live-runs"
import { attachmentType, formatBytes } from "./v5-attachments"

const RUN_ID = /^[A-Za-z0-9_-]{1,80}$/
const SHOWN = 4
const REFRESH_MS = 500

export interface RunFile { path: string; relative: string; name: string; size: number }

/** The files a run made for the person, documents that open in an application first. Images show in the reply itself. */
export function runFiles(rows: unknown, runId: string, crewId?: string | null, slug?: string | null): RunFile[] {
  if (!Array.isArray(rows) || !RUN_ID.test(runId)) return []
  const files = new Map<string, RunFile>()
  for (const row of rows as Partial<FileEntry>[]) {
    if (!row || typeof row.path !== "string" || typeof row.name !== "string" || row.is_dir !== false) continue
    const relative = relativeToAgent(row.path, crewId, slug)
    if (!isRunOutputPath(relative, runId) || /\.(png|jpe?g|webp)$/i.test(relative)) continue
    files.set(row.path, { path: row.path, relative, name: row.name, size: typeof row.size === "number" ? row.size : 0 })
  }
  const rank = (file: RunFile) => chatCraftApp(file.name)?.opens ? 0 : isClientArtifactPath(file.relative) ? 1 : 2
  return [...files.values()].sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name))
}

interface Props {
  agentId: string
  workspaceId: string
  chatId: string
  runId: string
  /** Shows the chat's copy of the file beside the conversation. */
  onOpenDocument?: (att: ChatAttachment) => void
  /** Previews a file no application opens (a web page, a CSV). */
  onPreview?: (path: string) => void
  /** Shown while no file of the run is known. */
  fallback?: ReactNode
}

/** The files of one finished reply, each opened with one click. Looked up once the reply comes into view. */
export function V5RunFiles(props: Props) {
  const { agentId, workspaceId, chatId, runId, fallback = null } = props
  const agent = useChatAgent()
  const viewer = useSessionSafe().data?.user?.id
  const mark = useRef<HTMLDivElement>(null)
  const [seen, setSeen] = useState(() => typeof IntersectionObserver === "undefined")
  useEffect(() => {
    if (seen || !mark.current) return
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) setSeen(true) }, { rootMargin: "200px 0px" })
    observer.observe(mark.current)
    return () => observer.disconnect()
  }, [seen])
  const query = useQuery({
    queryKey: ["chat-run-files", workspaceId, { agentId, chatId, runId, viewer }],
    enabled: seen && !!viewer && !!chatId && RUN_ID.test(runId),
    queryFn: async ({ signal }) => {
      const params = new URLSearchParams({ workspace_id: workspaceId, recursive: "true", subdir: `runs/${runId}` })
      const response = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/files?${params}`, { signal, cache: "no-store" })
      if (!response.ok) throw new Error(String(response.status))
      return await response.json() as unknown
    },
    retry: 1, staleTime: 30_000,
  })
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(() => () => { if (timer.current) clearTimeout(timer.current) }, [])
  const refresh = () => {
    if (!seen || !viewer) return
    if (timer.current) clearTimeout(timer.current)
    timer.current = setTimeout(() => { timer.current = null; void query.refetch() }, REFRESH_MS)
  }
  useRealtimeEventSafe("file.event", event => { if (isRunFileEvent(event.payload, agent?.slug, runId)) refresh() })
  useRealtimeEventSafe("run.completed", event => { if (event.payload?.run_id === runId) refresh() })
  useRealtimeEventSafe("realtime.reconnected", refresh)

  const [all, setAll] = useState(false)
  // A file list the reader may no longer see is not kept on screen.
  const files = query.isError ? [] : runFiles(query.data, runId, agent?.crewId, agent?.slug)
  if (!files.length) return <div ref={mark} className="empty:-mt-2">{fallback}</div>
  const shown = all ? files : files.slice(0, SHOWN)
  return <div ref={mark} data-testid="v5-run-files" className="flex max-w-md flex-col gap-1.5">
    {shown.map((file, index) => <RunFileCard key={file.path} file={file} first={index === 0} {...props} />)}
    {files.length > shown.length && <button type="button" onClick={() => setAll(true)}
      className="self-start text-label text-muted-foreground underline underline-offset-2 coarse:min-h-[44px]">Show all {files.length} files</button>}
  </div>
}

function RunFileCard({ file, agentId, workspaceId, chatId, onOpenDocument, onPreview, runId, first }: Props & { file: RunFile; first: boolean }) {
  const [opening, setOpening] = useState(false)
  const [failed, setFailed] = useState<string | null>(null)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const app = chatCraftApp(file.name)
  const Icon = fileKindIcon(file.name)
  const download = artifactDownloadUrl(agentId, workspaceId, file.path)
  const document = Boolean(app?.opens && onOpenDocument)
  const previews = !document && Boolean(onPreview) && isClientArtifactPath(file.relative)

  const open = async (automatic = false) => {
    if (!document) { onPreview?.(file.path); return }
    if (pending.current) return
    const controller = pending.current = new AbortController()
    setOpening(true); setFailed(null)
    try {
      const att = await attachCopyToChat({ workspaceId, agentId, chatId, download, name: file.name, signal: controller.signal })
      if (!controller.signal.aborted && (!automatic || panel?.mayOpenByItself?.())) onOpenDocument?.(att)
    } catch (error) {
      if (!controller.signal.aborted) setFailed(`It couldn’t be opened: ${error instanceof Error && error.message ? error.message : "Try again."}`)
    } finally {
      pending.current = null
      if (!controller.signal.aborted) setOpening(false)
    }
  }
  // The first file of a reply written just now opens beside the chat by itself, only into an empty panel.
  const panel = useSheetPanel()
  useEffect(() => {
    if (!first || !(document || previews) || !panel?.mayOpenByItself || !takeLiveRun(runId)) return
    if (panel.mayOpenByItself()) void open(true)
  }, [first, document, previews, panel?.mayOpenByItself, runId]) // eslint-disable-line react-hooks/exhaustive-deps -- once per reply
  const label = <>
    <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
    <span className="min-w-0 flex-1">
      <span className="block truncate text-foreground" title={file.name}>{file.name}</span>
      <span className="block text-micro text-muted-foreground">{app?.label ?? attachmentType(file.name)} · {formatBytes(file.size)}</span>
    </span>
  </>
  return <div className="min-w-0">
    <div className="flex min-w-0 items-stretch overflow-hidden rounded-lg border">
      {document || previews ? <button type="button" onClick={() => void open()} disabled={opening} aria-busy={opening} aria-label={`Open ${file.name}`}
        className="flex min-w-0 flex-1 items-center gap-2.5 px-3 py-2 text-left text-label transition-colors hover:bg-accent coarse:min-h-[44px]">
        {label}
        <span className="flex shrink-0 items-center gap-1.5 text-muted-foreground">{opening && <Spinner className="size-3.5" />}{opening ? "Opening…" : "Open"}</span>
      </button> : <div className="flex min-w-0 flex-1 items-center gap-2.5 px-3 py-2 text-label">{label}</div>}
      <AuthenticatedDownload href={download} download={file.name} aria-label={`Download ${file.name}`} title="Download"
        className="flex w-10 shrink-0 items-center justify-center border-l text-muted-foreground transition-colors hover:bg-accent coarse:w-[44px]">
        <Download className="size-4" aria-hidden="true" />
      </AuthenticatedDownload>
    </div>
    {failed && <p role="alert" className="mt-1 text-label text-destructive">{failed}</p>}
  </div>
}
