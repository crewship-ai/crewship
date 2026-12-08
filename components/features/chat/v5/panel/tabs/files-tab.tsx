"use client"

import { useCallback, useEffect, useRef, useState, type DragEvent } from "react"
import { AlertCircle, Bot, Check, ChevronDown, ChevronRight, Code2, File, FileImage, FileText, Folder, Grid2x2, Plus, Upload, Users, type LucideIcon } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"
import { CrewSharedFiles } from "./crew-shared-files"
import { cn } from "@/lib/utils"

import { buildTopLevelTree, findTreeNode, insertTreeChildren, type FileEntry, type TreeNode } from "../../../chat-tree-row"
import { httpError, scopeErrorMessage, useRetry } from "../../../scope-fetch"
import type { V5PanelFile } from "../types"
import { formatFileSize } from "./format"

type Ready = Extract<Listing, { status: "ready" }>

/** The folder a drop on the empty area goes to: the agent's home, or the workspace root. */
function rootFolder(listing: Ready): string {
  return listing.root === "agent" && listing.crewId && listing.agentSlug ? `${listing.crewId}/${listing.agentSlug}` : ""
}

/** How the drop line names the current root. */
function placeName(listing: Ready): string {
  return listing.root === "agent" ? `${listing.agentName || listing.agentSlug}’s folder` : "the crew folder"
}

function FileIcon({ name }: { name: string }) {
  const Icon = fileKindIcon(name)
  return <Icon className={cn("size-3.5 shrink-0 text-muted-foreground", Icon === Grid2x2 && "text-sheet")} aria-hidden />
}

const crewRelative = (crewId: string, path: string) => path.startsWith(`${crewId}/`) ? path.slice(crewId.length + 1) : path

/** Upload one file into a crew folder through the crew file route (`create` role, checked by the server). */
export async function uploadToCrewFolder({ workspaceId, crewId, folder, file }: { workspaceId: string; crewId: string; folder: string; file: File }): Promise<void> {
  const relative = [crewRelative(crewId, folder).replace(/\/+$/, ""), file.name].filter(Boolean).join("/")
  const response = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files/save?workspace_id=${encodeURIComponent(workspaceId)}&path=${encodeURIComponent(relative)}`, {
    method: "PUT", headers: { "Content-Type": file.type || "application/octet-stream" }, body: file,
  })
  if (!response.ok) throw httpError(response.status)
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
export type FilesStatus = { kind: "uploading"; text: string } | { kind: "done"; text: string } | { kind: "failed"; text: string } | null

/** The one line a finished drop leaves: every file in, some refused, or none. */
export function dropStatus(names: string[], failed: number, cause?: string, place = "the crew folder"): FilesStatus {
  const total = names.length
  if (!failed) return { kind: "done", text: total === 1 ? `${names[0]} is in ${place}.` : `${total} files are in ${place}.` }
  const why = cause ? ` ${cause}` : ""
  if (failed === total) return { kind: "failed", text: (total === 1 ? `${names[0]} wasn’t uploaded.` : `None of the ${total} files were uploaded.`) + why }
  return { kind: "failed", text: `${failed} of ${total} files weren’t uploaded.` + why }
}

type Listing = { status: "loading" } | { status: "error"; message: string }
  | { status: "ready"; crewId: string | null; crewName?: string | null; agentSlug?: string | null; agentName?: string | null; root: V5FilesRoot; tree: TreeNode[] }

/** Where the tab is rooted: the agent's home folder in the crew workspace (`<crew>/<agent-slug>`) or the whole workspace. */
export type V5FilesRoot = "agent" | "crew"

/** Dot-folders and dot-files (.agents, .claude, .cursor, .factory, .opencode …) stay behind "Show hidden files". */
export function hiddenFileName(name: string): boolean {
  return name.startsWith(".")
}

/** P9: the crew folder as a tree with collapse and sizes; "+" adds a file to the message; a drop uploads into the folder. */
export function V5FilesTab({ agentId, workspaceId, onAddFileToMessage, onPreviewFile }: {
  agentId: string
  workspaceId: string | null
  onAddFileToMessage: (file: V5PanelFile) => void
  onPreviewFile?: (file: V5PanelFile, opener: HTMLButtonElement) => void
}) {
  const { nonce, retry } = useRetry()
  const [listing, setListing] = useState<Listing>({ status: "loading" })
  const [open, setOpen] = useState<Set<string>>(new Set())
  const [loadingDirs, setLoadingDirs] = useState<Set<string>>(new Set())
  const [dropTarget, setDropTarget] = useState<string | null>(null)
  const [uploading, setUploading] = useState(0)
  const [status, setStatus] = useState<FilesStatus>(null)
  // Chatting with an agent opens its own folder; the switch widens to the crew's whole workspace.
  const [root, setRoot] = useState<V5FilesRoot>("agent")
  const [showHidden, setShowHidden] = useState(false)
  const generation = useRef(0)

  useEffect(() => {
    if (!workspaceId) return
    const controller = new AbortController()
    const gen = ++generation.current
    setListing({ status: "loading" })
    setOpen(new Set())
    const ws = encodeURIComponent(workspaceId)
    ;(async () => {
      const agentResponse = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}?workspace_id=${ws}`, { signal: controller.signal })
      if (!agentResponse.ok) throw httpError(agentResponse.status)
      const agent: { crew_id?: string | null; crew_name?: string | null; crew?: { name?: string | null } | null; slug?: string | null; name?: string | null } = await agentResponse.json()
      const crewId = agent?.crew_id ?? null
      if (!crewId) { if (gen === generation.current) setListing({ status: "ready", crewId: null, root: "crew", tree: [] }); return }
      const slug = agent?.slug || null
      const actual: V5FilesRoot = root === "agent" && slug ? "agent" : "crew"
      const subdir = actual === "agent" ? `&subdir=${encodeURIComponent(slug!)}` : ""
      const filesResponse = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files?workspace_id=${ws}${subdir}`, { signal: controller.signal })
      // An agent that has not written anything yet has no folder: that is an empty home, not an error.
      let rows: FileEntry[] | null = []
      if (!(actual === "agent" && filesResponse.status === 404)) {
        // The crew's files are for its members (and workspace owners and admins).
        if (filesResponse.status === 403) throw new Error("Only members of this crew can open its files.")
        if (!filesResponse.ok) throw httpError(filesResponse.status)
        rows = await filesResponse.json()
      }
      if (gen === generation.current) setListing({ status: "ready", crewId, crewName: agent?.crew?.name ?? agent?.crew_name, agentSlug: slug, agentName: agent?.name, root: actual, tree: buildTopLevelTree(rows ?? []) })
    })().catch((error: unknown) => {
      if (controller.signal.aborted || gen !== generation.current) return
      setListing({ status: "error", message: scopeErrorMessage(error) })
    })
    return () => controller.abort()
  }, [agentId, workspaceId, nonce, root])

  const loadDir = useCallback((crewId: string, path: string) => {
    if (!workspaceId) return
    const gen = generation.current
    setLoadingDirs(previous => new Set(previous).add(path))
    apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files?workspace_id=${encodeURIComponent(workspaceId)}&subdir=${encodeURIComponent(crewRelative(crewId, path))}`)
      .then(r => { if (!r.ok) throw httpError(r.status); return r.json() as Promise<FileEntry[] | null> })
      .then(rows => { if (gen === generation.current) setListing(l => l.status === "ready" ? { ...l, tree: insertTreeChildren(l.tree, path, rows ?? []) } : l) })
      .catch((error: unknown) => {
        if (gen !== generation.current) return
        // Never leave a failed folder open: open-and-empty would say it has nothing in it.
        setOpen(previous => { const next = new Set(previous); next.delete(path); return next })
        setStatus({ kind: "failed", text: `This folder couldn’t be loaded: ${scopeErrorMessage(error)}` })
      })
      .finally(() => setLoadingDirs(previous => { const next = new Set(previous); next.delete(path); return next }))
  }, [workspaceId])

  const toggle = (crewId: string, node: TreeNode) => {
    const opening = !open.has(node.path)
    setOpen(previous => { const next = new Set(previous); if (opening) next.add(node.path); else next.delete(node.path); return next })
    if (opening && !node.childrenLoaded) loadDir(crewId, node.path)
  }

  const drop = async (event: DragEvent, folder: string) => {
    event.preventDefault()
    event.stopPropagation()
    setDropTarget(null)
    if (listing.status !== "ready" || !listing.crewId || !workspaceId) return
    const files = [...(event.dataTransfer?.files ?? [])]
    if (!files.length) return
    const crewId = listing.crewId
    setUploading(n => n + files.length)
    setStatus({ kind: "uploading", text: files.length === 1 ? `Uploading ${files[0].name}…` : `Uploading ${files.length} files…` })
    const target = folder || rootFolder(listing)
    const results = await Promise.allSettled(files.map(file => uploadToCrewFolder({ workspaceId, crewId, folder: target, file })))
    setUploading(n => n - files.length)
    const rejected = results.filter((r): r is PromiseRejectedResult => r.status === "rejected")
    // One cause, one message: when every refusal has the same reason, say it once.
    const causes = [...new Set(rejected.map(r => scopeErrorMessage(r.reason)))]
    setStatus(dropStatus(files.map(f => f.name), rejected.length, causes.length === 1 ? causes[0] : undefined, folder ? `the ${folder.split("/").pop() ?? folder} folder` : placeName(listing)))
    if (folder && listing.tree.some(n => findTreeNode(n, folder))) loadDir(crewId, folder)
    else retry()
  }
  const dragOver = (event: DragEvent, folder: string) => {
    if (![...(event.dataTransfer?.types ?? [])].includes("Files")) return
    event.preventDefault()
    event.stopPropagation()
    if (dropTarget !== folder) setDropTarget(folder)
  }

  if (!workspaceId) return <p className="p-3 text-sm text-muted-foreground">Select a workspace to see the crew’s files.</p>
  if (listing.status === "loading") return <p role="status" className="flex items-center gap-2 p-3 text-xs text-muted-foreground"><Spinner className="size-3" />Loading the crew’s files…</p>
  if (listing.status === "error") return <div role="alert" className="space-y-2 p-3 text-xs text-muted-foreground"><p>The crew’s files could not be loaded: {listing.message}</p>
    <button type="button" onClick={retry} className="rounded-md border px-2.5 py-1 text-foreground hover:bg-accent coarse:min-h-[44px]">Try again</button></div>
  if (!listing.crewId) return <p className="p-3 text-sm text-muted-foreground">This agent is in no crew, so there is no crew folder.</p>
  const crewId = listing.crewId

  const visible = (nodes: TreeNode[]) => showHidden ? nodes : nodes.filter(node => !hiddenFileName(node.name))
  const hiddenCount = listing.tree.filter(node => hiddenFileName(node.name)).length
  const rows = (nodes: TreeNode[], depth: number): React.ReactNode => visible(nodes).map(node => {
    if (node.is_dir) {
      const expanded = open.has(node.path)
      return <li key={node.path} role="treeitem" aria-expanded={expanded} aria-selected={false}
        onDragOver={event => dragOver(event, node.path)} onDragLeave={() => setDropTarget(t => t === node.path ? null : t)} onDrop={event => void drop(event, node.path)}>
        <button type="button" onClick={() => toggle(crewId, node)} style={{ paddingLeft: 6 + depth * 14 }}
          className={cn("flex w-full items-center gap-2 rounded-md py-1.5 pr-2 text-left text-body font-medium text-muted-foreground outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]", dropTarget === node.path && "bg-primary/10 ring-1 ring-primary/40")}>
          {expanded ? <ChevronDown className="size-3" aria-hidden /> : <ChevronRight className="size-3" aria-hidden />}
          <Folder className="size-3.5" aria-hidden /><span className="min-w-0 flex-1 truncate">{node.name}</span>
          {loadingDirs.has(node.path) && <Spinner className="size-3" />}
        </button>
        {expanded && node.children.length > 0 && <ul role="group">{rows(node.children, depth + 1)}</ul>}
      </li>
    }
    const file = { path: node.path, name: node.name, size: node.size, crewId }
    const label = <>
      <FileIcon name={file.name} />
      <span className="min-w-0 flex-1 truncate">{file.name}</span>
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

  return <div className={cn("min-h-full p-3", dropTarget === "" && "bg-primary/5")}
    onDragOver={event => dragOver(event, "")} onDragLeave={() => setDropTarget(t => t === "" ? null : t)} onDrop={event => void drop(event, "")}>
    <CrewSharedFiles workspaceId={workspaceId} crewId={crewId} crewName={listing.crewName} />
    {listing.agentSlug && <div role="radiogroup" aria-label="Show files of" className="mx-1 mb-2.5 inline-flex rounded-lg bg-muted p-0.5 text-xs">
      {(["agent", "crew"] as const).map(value => <button key={value} type="button" role="radio" aria-checked={listing.root === value} data-testid={`v5-files-root-${value}`}
        onClick={() => { if (root !== value) { setStatus(null); setRoot(value) } }}
        className={cn("min-h-7 rounded-md px-3 font-medium outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]",
          listing.root === value ? "bg-background text-foreground shadow-[0_0_0_0.5px_var(--border)]" : "text-muted-foreground hover:text-foreground")}>
        {value === "agent" ? listing.agentName || listing.agentSlug : "Crew"}
      </button>)}
    </div>}
    <nav aria-label="Folder" className="mx-1 mb-2.5"><p className="flex items-center gap-1.5 text-label text-muted-foreground">
      {listing.root === "agent"
        ? <><Bot className="size-3.5" aria-hidden /><span className="text-foreground">{listing.agentName || listing.agentSlug}</span><span aria-hidden className="opacity-60">/</span><span>home</span></>
        : <><Users className="size-3.5" aria-hidden />{listing.crewName || "Crew"}<span aria-hidden className="opacity-60">/</span><span className="text-foreground">workspace</span></>}
    </p></nav>
    {visible(listing.tree).length === 0 ? <p className="mx-1 text-xs text-muted-foreground">{listing.root === "agent" ? `${listing.agentName || "This agent"}’s folder is empty.` : "The crew folder is empty."}</p>
      : <ul role="tree" aria-label={listing.root === "agent" ? `${listing.agentName || "Agent"} files` : "Crew files"}>{rows(listing.tree, 0)}</ul>}
    {(hiddenCount > 0 || showHidden) && <label className="mx-1 mt-2 flex w-fit cursor-pointer items-center gap-1.5 text-micro text-muted-foreground coarse:min-h-[44px]">
      <input type="checkbox" checked={showHidden} onChange={event => setShowHidden(event.target.checked)} className="size-3 accent-primary" />
      Show hidden files{hiddenCount > 0 && !showHidden ? ` (${hiddenCount})` : ""}
    </label>}
    <p data-testid="v5-files-status" data-state={status?.kind ?? "idle"} className={cn("mx-1 mt-3 flex items-start gap-1.5 text-xs", status?.kind === "failed" ? "text-destructive" : "text-muted-foreground")}
      role={status?.kind === "failed" ? "alert" : "status"}>
      {uploading > 0 || status?.kind === "uploading" ? <><Spinner className="mt-px size-3 shrink-0" />{status?.text ?? "Uploading…"}</>
        : status?.kind === "done" ? <><Check className="mt-px size-3 shrink-0 text-success" aria-hidden />{status.text}</>
        : status?.kind === "failed" ? <><AlertCircle className="mt-px size-3 shrink-0" aria-hidden />{status.text}</>
        : <><Upload className="mt-px size-3 shrink-0" aria-hidden />Drop files here to put them in {placeName(listing)}.</>}
    </p>
  </div>
}
