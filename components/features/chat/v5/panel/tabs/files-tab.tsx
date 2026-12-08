"use client"

import { useCallback, useEffect, useRef, useState, type ChangeEvent, type DragEvent } from "react"
import { AlertCircle, Bot, Check, ChevronDown, ChevronRight, Code2, File, FileImage, FileText, Folder, Grid2x2, Lock, Plus, RotateCcw, Upload, Users, type LucideIcon } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { fileErrorMessage, fileRequestError, networkFileError } from "@/lib/crew-files/errors"
import { crewContentPath, crewListSubdir, crewSharedKey, dropTarget, DROP_REFUSAL_TEXT } from "@/lib/crew-files/paths"
import { uploadCrewFiles, type UploadOutcome } from "@/lib/crew-files/upload"
import { isManagerTier } from "@/lib/permissions/tiers"
import { cn } from "@/lib/utils"

import { buildTopLevelTree, findTreeNode, insertTreeChildren, type FileEntry, type TreeNode } from "../../../chat-tree-row"
import { useRetry } from "../../../scope-fetch"
import type { V5PanelFile } from "../types"
import { formatFileSize } from "./format"

type Ready = Extract<Listing, { status: "ready" }>

/** The folder (storage key) a drop on the empty area goes to: the agent's home, or Crew shared. */
function rootFolder(listing: Ready): string {
  if (!listing.crewId) return ""
  return listing.root === "agent" && listing.agentSlug ? `${listing.crewId}/${listing.agentSlug}` : crewSharedKey(listing.crewId)
}

/** How the status line names a drop target. */
function placeName(listing: Ready, folder: string): string {
  if (!listing.crewId) return "the crew folder"
  if (folder === crewSharedKey(listing.crewId)) return "Crew shared"
  if (folder === `${listing.crewId}/${listing.agentSlug}`) return `${listing.agentName || listing.agentSlug}’s home`
  return `the ${folder.split("/").pop() ?? folder} folder`
}

/** Who sees what lands in a target, said before the drop. */
function audienceOf(listing: Ready, folder: string): string {
  if (listing.crewId && folder.startsWith(crewSharedKey(listing.crewId))) return `Shared · ${listing.crewName || "this crew"}`
  return `${listing.agentName || listing.agentSlug || "Agent"} · home · ${listing.crewName || "crew"} members`
}

function FileIcon({ name }: { name: string }) {
  const Icon = fileKindIcon(name)
  return <Icon className={cn("size-3.5 shrink-0 text-muted-foreground", Icon === Grid2x2 && "text-sheet")} aria-hidden />
}

/** The icon of a file by its extension (ref 03): sheets, documents, code, images, anything else. */
export function fileKindIcon(name: string): LucideIcon {
  const ext = name.includes(".") ? name.split(".").pop()!.toLowerCase() : ""
  if (["xlsx", "xls", "xlsm", "csv", "tsv", "ods"].includes(ext)) return Grid2x2
  if (["pdf", "doc", "docx", "md", "txt", "rtf", "odt", "html", "htm"].includes(ext)) return FileText
  if (["png", "jpg", "jpeg", "gif", "webp", "svg"].includes(ext)) return FileImage
  if (["py", "js", "ts", "tsx", "jsx", "sh", "go", "rb", "sql", "json", "yaml", "yml", "toml", "r", "ipynb"].includes(ext)) return Code2
  return File
}

/** What the last drop or folder read did, said once in the tab (no toasts). */
export type FilesStatus =
  | { kind: "uploading"; text: string }
  | { kind: "done"; text: string }
  | { kind: "failed"; text: string; failures?: { name: string; message: string }[] }
  | { kind: "hint"; text: string }
  | null

/** The one line a finished drop leaves: every file in, some refused, or none. */
export function dropStatus(names: string[], failed: number, cause?: string, place = "the crew folder"): FilesStatus {
  const total = names.length
  if (!failed) return { kind: "done", text: total === 1 ? `${names[0]} is in ${place}.` : `${total} files are in ${place}.` }
  const why = cause ? ` ${cause}` : ""
  if (failed === total) return { kind: "failed", text: (total === 1 ? `${names[0]} wasn’t uploaded.` : `None of the ${total} files were uploaded.`) + why }
  return { kind: "failed", text: `${failed} of ${total} files weren’t uploaded.` + why }
}

/**
 * The status after an upload, per file: which landed and which did not, with
 * each refusal's reason when they differ, so a retry resends only the failures.
 */
export function uploadStatus(outcome: UploadOutcome, place: string, agent = "the agent"): FilesStatus {
  const names = [...outcome.succeeded, ...outcome.failed.map(f => f.file)].map(f => f.name)
  const causes = [...new Set(outcome.failed.map(f => f.message))]
  const base = dropStatus(names, outcome.failed.length, causes.length === 1 ? causes[0] : undefined, place)
  const waiting = outcome.staged.length
    ? ` The crew is idle, so ${agent} sees ${outcome.staged.length === 1 && outcome.succeeded.length === 1 ? "it" : outcome.staged.length === outcome.succeeded.length ? "them" : outcome.staged.map(f => f.name).join(", ")} when the crew next starts.`
    : ""
  if (base?.kind === "done") return { kind: "done", text: base.text + waiting }
  if (base?.kind !== "failed") return base
  const landed = outcome.succeeded.length ? ` In ${place}: ${outcome.succeeded.map(f => f.name).join(", ")}.` : ""
  return { kind: "failed", text: base.text + landed + waiting, failures: causes.length > 1 ? outcome.failed.map(f => ({ name: f.file.name, message: f.message })) : undefined }
}

const READ_ONLY_LINE = "Read-only: you can open and download files here, not upload."

type Listing = { status: "loading" } | { status: "error"; message: string }
  | { status: "ready"; crewId: string | null; crewName?: string | null; agentSlug?: string | null; agentName?: string | null; root: V5FilesRoot; tree: TreeNode[] }

/** Where the tab is rooted: the agent's home folder in the crew workspace (`<crew>/<agent-slug>`) or the whole workspace. */
export type V5FilesRoot = "agent" | "crew"

/** Dot-folders and dot-files (.agents, .claude, .cursor, .factory, .opencode …) stay behind "Show hidden files". */
export function hiddenFileName(name: string): boolean {
  return name.startsWith(".")
}

/** The Crew shared folder at the top of the crew view: always there, listed on demand. */
function sharedNode(crewId: string): TreeNode {
  return { path: crewSharedKey(crewId), name: "Crew shared", size: 0, is_dir: true, children: [], childrenLoaded: false }
}

async function listCrewFolder(crewId: string, workspaceId: string, subdir: string, signal?: AbortSignal): Promise<FileEntry[]> {
  const query = subdir ? `&subdir=${encodeURIComponent(subdir)}` : ""
  let response: Response
  try {
    response = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files?workspace_id=${encodeURIComponent(workspaceId)}${query}`, { signal })
  } catch (error) {
    if (signal?.aborted) throw error
    throw networkFileError(error)
  }
  if (!response.ok) throw await fileRequestError(response, "read")
  return ((await response.json()) as FileEntry[] | null) ?? []
}

/** P9: the crew folder as a tree with collapse and sizes; "+" adds a file to the message; a drop uploads into the folder. */
export function V5FilesTab({ agentId, workspaceId, onAddFileToMessage, onPreviewFile }: {
  agentId: string
  workspaceId: string | null
  onAddFileToMessage: (file: V5PanelFile) => void
  onPreviewFile?: (file: V5PanelFile, opener: HTMLButtonElement) => void
}) {
  const { role } = useWorkspace()
  const { nonce, retry } = useRetry()
  const [listing, setListing] = useState<Listing>({ status: "loading" })
  const [open, setOpen] = useState<Set<string>>(new Set())
  const [loadingDirs, setLoadingDirs] = useState<Set<string>>(new Set())
  const [dropFolder, setDropFolder] = useState<string | null>(null)
  const [uploading, setUploading] = useState(0)
  const [status, setStatus] = useState<FilesStatus>(null)
  const [failedFiles, setFailedFiles] = useState<{ folder: string; files: File[] } | null>(null)
  // A 403 on a write while the panel is open: the role changed under us. The
  // server decided; the panel follows until the next listing.
  const [writeRefused, setWriteRefused] = useState(false)
  // Chatting with an agent opens its own folder; the switch widens to the crew's whole workspace.
  const [root, setRoot] = useState<V5FilesRoot>("agent")
  const [showHidden, setShowHidden] = useState(false)
  const generation = useRef(0)
  const picker = useRef<HTMLInputElement>(null)
  const canWrite = isManagerTier(role) && !writeRefused

  useEffect(() => {
    if (!workspaceId) return
    const controller = new AbortController()
    const gen = ++generation.current
    setListing({ status: "loading" })
    setOpen(new Set())
    setWriteRefused(false)
    const ws = encodeURIComponent(workspaceId)
    ;(async () => {
      let agentResponse: Response
      try {
        agentResponse = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}?workspace_id=${ws}`, { signal: controller.signal })
      } catch (error) {
        if (controller.signal.aborted) throw error
        throw networkFileError(error)
      }
      if (!agentResponse.ok) throw await fileRequestError(agentResponse, "read")
      const agent: { crew_id?: string | null; crew_name?: string | null; slug?: string | null; name?: string | null } = await agentResponse.json()
      const crewId = agent?.crew_id ?? null
      if (!crewId) { if (gen === generation.current) setListing({ status: "ready", crewId: null, root: "crew", tree: [] }); return }
      const slug = agent?.slug || null
      const actual: V5FilesRoot = root === "agent" && slug ? "agent" : "crew"
      let rows: FileEntry[] = []
      try {
        rows = await listCrewFolder(crewId, workspaceId, actual === "agent" ? slug! : "", controller.signal)
      } catch (error) {
        // An agent that has not written anything yet has no folder: that is an empty home, not an error.
        if (!(actual === "agent" && (error as { status?: number })?.status === 404)) throw error
      }
      const tree = buildTopLevelTree(rows)
      if (gen === generation.current) setListing({ status: "ready", crewId, crewName: agent?.crew_name, agentSlug: slug, agentName: agent?.name, root: actual, tree: actual === "crew" ? [sharedNode(crewId), ...tree] : tree })
    })().catch((error: unknown) => {
      if (controller.signal.aborted || gen !== generation.current) return
      setListing({ status: "error", message: fileErrorMessage(error) })
    })
    return () => controller.abort()
  }, [agentId, workspaceId, nonce, root])

  const loadDir = useCallback((crewId: string, path: string) => {
    if (!workspaceId) return
    const gen = generation.current
    const subdir = crewListSubdir(crewId, path)
    if (subdir === null) return
    setLoadingDirs(previous => new Set(previous).add(path))
    listCrewFolder(crewId, workspaceId, subdir)
      .then(rows => { if (gen === generation.current) setListing(l => l.status === "ready" ? { ...l, tree: insertTreeChildren(l.tree, path, rows) } : l) })
      .catch((error: unknown) => {
        if (gen !== generation.current) return
        // Never leave a failed folder open: open-and-empty would say it has nothing in it.
        setOpen(previous => { const next = new Set(previous); next.delete(path); return next })
        setStatus({ kind: "failed", text: `This folder couldn’t be loaded: ${fileErrorMessage(error)}` })
      })
      .finally(() => setLoadingDirs(previous => { const next = new Set(previous); next.delete(path); return next }))
  }, [workspaceId])

  const toggle = (crewId: string, node: TreeNode) => {
    const opening = !open.has(node.path)
    setOpen(previous => { const next = new Set(previous); if (opening) next.add(node.path); else next.delete(node.path); return next })
    if (opening && !node.childrenLoaded) loadDir(crewId, node.path)
  }

  const upload = async (files: File[], folderKey: string) => {
    if (listing.status !== "ready" || !listing.crewId || !workspaceId || !files.length) return
    const crewId = listing.crewId
    const place = placeName(listing, folderKey)
    setFailedFiles(null)
    setUploading(n => n + files.length)
    setStatus({ kind: "uploading", text: files.length === 1 ? `Uploading ${files[0].name} to ${place}…` : `Uploading ${files.length} files to ${place}…` })
    const outcome = await uploadCrewFiles({ workspaceId, crewId, folderKey, files })
    setUploading(n => n - files.length)
    if (outcome.failed.some(f => f.status === 403)) setWriteRefused(true)
    setFailedFiles(outcome.failed.length && !outcome.failed.every(f => f.status === 403) ? { folder: folderKey, files: outcome.failed.map(f => f.file) } : null)
    setStatus(uploadStatus(outcome, place, listing.agentName || undefined))
    if (!outcome.succeeded.length) return
    // Show what landed: open the target and list it again.
    const known = listing.tree.some(n => findTreeNode(n, folderKey))
    if (known) {
      setOpen(previous => new Set(previous).add(folderKey))
      loadDir(crewId, folderKey)
    } else retry()
  }

  const drop = (event: DragEvent, folder: string) => {
    event.preventDefault()
    event.stopPropagation()
    setDropFolder(null)
    if (listing.status !== "ready" || !listing.crewId || !canWrite) return
    const target = folder || rootFolder(listing)
    if (!dropTarget(listing.crewId, target).ok) return
    void upload([...(event.dataTransfer?.files ?? [])], target)
  }
  const dragOver = (event: DragEvent, folder: string) => {
    if (![...(event.dataTransfer?.types ?? [])].includes("Files")) return
    event.stopPropagation()
    if (listing.status !== "ready" || !listing.crewId) return
    const target = folder || rootFolder(listing)
    const verdict = dropTarget(listing.crewId, target)
    if (!canWrite || !verdict.ok) {
      // No preventDefault: the browser shows "no drop" and the line says why.
      if (event.dataTransfer) event.dataTransfer.dropEffect = "none"
      setDropFolder(null)
      const text = !canWrite ? READ_ONLY_LINE : DROP_REFUSAL_TEXT[verdict.ok ? "outside" : verdict.reason]
      setStatus(s => s?.kind === "hint" && s.text === text ? s : { kind: "hint", text })
      return
    }
    event.preventDefault()
    if (dropFolder !== target) {
      setDropFolder(target)
      setStatus({ kind: "hint", text: `Drop to upload to ${placeName(listing, target)} · ${audienceOf(listing, target)}` })
    }
  }
  const dragLeave = (folder: string) => {
    setDropFolder(t => t === folder ? null : t)
    setStatus(s => s?.kind === "hint" ? null : s)
  }
  const picked = (event: ChangeEvent<HTMLInputElement>) => {
    const files = [...(event.target.files ?? [])]
    event.target.value = ""
    if (listing.status === "ready") void upload(files, rootFolder(listing))
  }

  if (!workspaceId) return <p className="p-3 text-sm text-muted-foreground">Select a workspace to see the crew’s files.</p>
  if (listing.status === "loading") return <p role="status" className="flex items-center gap-2 p-3 text-xs text-muted-foreground"><Spinner className="size-3" />Loading the crew’s files…</p>
  if (listing.status === "error") return <div role="alert" className="space-y-2 p-3 text-xs text-muted-foreground"><p>The crew’s files could not be loaded: {listing.message}</p>
    <button type="button" onClick={retry} className="rounded-md border px-2.5 py-1 text-foreground hover:bg-accent coarse:min-h-[44px]">Try again</button></div>
  if (!listing.crewId) return <p className="p-3 text-sm text-muted-foreground">This agent is in no crew, so there is no crew folder.</p>
  const crewId = listing.crewId
  const home = rootFolder(listing)

  const visible = (nodes: TreeNode[]) => showHidden ? nodes : nodes.filter(node => !hiddenFileName(node.name))
  const hiddenCount = listing.tree.filter(node => hiddenFileName(node.name)).length
  const rows = (nodes: TreeNode[], depth: number): React.ReactNode => visible(nodes).map(node => {
    if (node.is_dir) {
      const expanded = open.has(node.path)
      const shared = node.path === crewSharedKey(crewId)
      return <li key={node.path} role="treeitem" aria-expanded={expanded} aria-selected={false} data-path={node.path}
        onDragOver={event => dragOver(event, node.path)} onDragLeave={() => dragLeave(node.path)} onDrop={event => drop(event, node.path)}>
        <button type="button" onClick={() => toggle(crewId, node)} style={{ paddingLeft: 6 + depth * 14 }}
          className={cn("flex w-full items-center gap-2 rounded-md py-1.5 pr-2 text-left text-body font-medium text-muted-foreground outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]", dropFolder === node.path && "bg-primary/10 ring-1 ring-primary/40")}>
          {expanded ? <ChevronDown className="size-3" aria-hidden /> : <ChevronRight className="size-3" aria-hidden />}
          {shared ? <Users className="size-3.5" aria-hidden /> : <Folder className="size-3.5" aria-hidden />}<span className="min-w-0 flex-1 truncate">{node.name}</span>
          {loadingDirs.has(node.path) && <Spinner className="size-3" />}
        </button>
        {expanded && node.childrenLoaded && node.children.length === 0 && !loadingDirs.has(node.path) &&
          <p style={{ paddingLeft: 26 + (depth + 1) * 14 }} className="py-1 text-micro text-muted-foreground">Empty folder</p>}
        {expanded && node.children.length > 0 && <ul role="group">{rows(node.children, depth + 1)}</ul>}
      </li>
    }
    // The path handed out is the one the content routes take, so preview and "+" can download it.
    const file = { path: crewContentPath(crewId, node.path) ?? node.path, name: node.name, size: node.size, crewId }
    const label = <>
      <FileIcon name={file.name} />
      <span className="min-w-0 flex-1 truncate">{file.name}</span>
      {node.pending && <small data-testid="v5-file-pending" title="Saved. The crew is idle, so the agent sees this file when the crew next starts."
        className="shrink-0 rounded bg-muted px-1 text-micro text-muted-foreground">Waiting for agent</small>}
      <small className="shrink-0 text-micro text-muted-foreground">{formatFileSize(file.size)}</small>
    </>
    return <li key={node.path} role="treeitem" aria-selected={false} className="group/file flex items-center gap-1 rounded-md hover:bg-accent">
      {onPreviewFile
        ? <button type="button" aria-label={`Preview ${file.name}`} onClick={event => onPreviewFile(file, event.currentTarget)}
          style={{ paddingLeft: 26 + depth * 14 }}
          className="kit-tap flex min-w-0 flex-1 items-center gap-2 rounded-md py-1.5 text-left text-body outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">{label}</button>
        : <span style={{ paddingLeft: 26 + depth * 14 }} className="flex min-w-0 flex-1 items-center gap-2 py-1.5 text-body">{label}</span>}
      <button type="button" aria-label={`Add ${file.name} to your message`} title="Add to chat" data-testid="v5-file-add"
        onClick={() => onAddFileToMessage(file)}
        className="mr-1 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground outline-none hover:bg-background hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
        <Plus className="size-3.5" aria-hidden />
      </button>
    </li>
  })

  const idleLine = canWrite ? `Drop files here to put them in ${placeName(listing, home)}.` : READ_ONLY_LINE
  return <div className={cn("min-h-full p-3", dropFolder === home && "bg-primary/5")} data-testid="v5-files-surface"
    onDragOver={event => dragOver(event, "")} onDragLeave={() => dragLeave(home)} onDrop={event => drop(event, "")}>
    {listing.agentSlug && <div role="radiogroup" aria-label="Show files of" className="mx-1 mb-2.5 inline-flex rounded-lg bg-muted p-0.5 text-xs">
      {(["agent", "crew"] as const).map(value => <button key={value} type="button" role="radio" aria-checked={listing.root === value} data-testid={`v5-files-root-${value}`}
        onClick={() => { if (root !== value) { setStatus(null); setFailedFiles(null); setRoot(value) } }}
        className={cn("min-h-7 rounded-md px-3 font-medium outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]",
          listing.root === value ? "bg-background text-foreground shadow-[0_0_0_0.5px_var(--border)]" : "text-muted-foreground hover:text-foreground")}>
        {value === "agent" ? listing.agentName || listing.agentSlug : "Crew"}
      </button>)}
    </div>}
    <div className="mx-1 mb-2.5 flex items-center gap-2">
      <nav aria-label="Folder" className="min-w-0 flex-1"><p className="flex items-center gap-1.5 text-label text-muted-foreground">
        {listing.root === "agent"
          ? <><Bot className="size-3.5" aria-hidden /><span className="text-foreground">{listing.agentName || listing.agentSlug}</span><span aria-hidden className="opacity-60">/</span><span>home</span></>
          : <><Users className="size-3.5" aria-hidden />{listing.crewName || "Crew"}<span aria-hidden className="opacity-60">/</span><span className="text-foreground">workspace</span></>}
      </p></nav>
      {canWrite
        ? <>
          <input ref={picker} type="file" multiple hidden onChange={picked} data-testid="v5-files-picker" />
          <button type="button" onClick={() => picker.current?.click()} title={`Upload to ${placeName(listing, home)}`}
            className="inline-flex shrink-0 items-center gap-1 rounded-md border px-2 py-0.5 text-micro text-foreground outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
            <Upload className="size-3" aria-hidden />Upload
          </button>
        </>
        : <span data-testid="v5-files-readonly" title="You can open and download files here, not change them."
          className="inline-flex shrink-0 items-center gap-1 rounded-md bg-muted px-2 py-0.5 text-micro text-muted-foreground"><Lock className="size-3" aria-hidden />Read-only</span>}
    </div>
    {visible(listing.tree).length === 0 ? <p className="mx-1 text-xs text-muted-foreground">{listing.root === "agent" ? `${listing.agentName || "This agent"}’s folder is empty.` : "The crew folder is empty."}</p>
      : <ul role="tree" aria-label={listing.root === "agent" ? `${listing.agentName || "Agent"} files` : "Crew files"}>{rows(listing.tree, 0)}</ul>}
    {(hiddenCount > 0 || showHidden) && <label className="mx-1 mt-2 flex w-fit cursor-pointer items-center gap-1.5 text-micro text-muted-foreground coarse:min-h-[44px]">
      <input type="checkbox" checked={showHidden} onChange={event => setShowHidden(event.target.checked)} className="size-3 accent-primary" />
      Show hidden files{hiddenCount > 0 && !showHidden ? ` (${hiddenCount})` : ""}
    </label>}
    <div data-testid="v5-files-status" data-state={status?.kind ?? "idle"} className={cn("mx-1 mt-3 text-xs", status?.kind === "failed" ? "text-destructive" : "text-muted-foreground")}
      role={status?.kind === "failed" ? "alert" : "status"}>
      <p className="flex items-start gap-1.5">
        {uploading > 0 || status?.kind === "uploading" ? <><Spinner className="mt-px size-3 shrink-0" />{status?.text ?? "Uploading…"}</>
          : status?.kind === "done" ? <><Check className="mt-px size-3 shrink-0 text-success" aria-hidden />{status.text}</>
          : status?.kind === "failed" ? <><AlertCircle className="mt-px size-3 shrink-0" aria-hidden />{status.text}</>
          : status?.kind === "hint" ? <><Upload className="mt-px size-3 shrink-0" aria-hidden />{status.text}</>
          : <><Upload className="mt-px size-3 shrink-0" aria-hidden />{idleLine}</>}
      </p>
      {status?.kind === "failed" && status.failures && <ul className="ml-4.5 mt-1 list-disc space-y-0.5 pl-3">
        {status.failures.map(f => <li key={f.name}><span className="font-medium">{f.name}</span>: {f.message}</li>)}
      </ul>}
      {failedFiles && uploading === 0 && <button type="button" onClick={() => void upload(failedFiles.files, failedFiles.folder)}
        className="mt-1.5 inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-foreground hover:bg-accent coarse:min-h-[44px]">
        <RotateCcw className="size-3" aria-hidden />Retry {failedFiles.files.length === 1 ? failedFiles.files[0].name : `the ${failedFiles.files.length} that failed`}
      </button>}
    </div>
  </div>
}
