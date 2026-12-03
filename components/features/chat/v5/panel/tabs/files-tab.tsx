"use client"

import { useCallback, useEffect, useRef, useState, type DragEvent } from "react"
import { AlertCircle, Check, ChevronDown, ChevronRight, Code2, File, FileImage, FileText, Folder, Grid2x2, Plus, Upload, Users, type LucideIcon } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"
import { cn } from "@/lib/utils"

import { buildTopLevelTree, findTreeNode, insertTreeChildren, type FileEntry, type TreeNode } from "../../../chat-tree-row"
import { httpError, scopeErrorMessage, useRetry } from "../../../scope-fetch"
import type { V5PanelFile } from "../types"
import { formatFileSize } from "./format"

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
export function dropStatus(names: string[], failed: number, cause?: string): FilesStatus {
  const total = names.length
  if (!failed) return { kind: "done", text: total === 1 ? `${names[0]} is in the crew folder.` : `${total} files are in the crew folder.` }
  const why = cause ? ` ${cause}` : ""
  if (failed === total) return { kind: "failed", text: (total === 1 ? `${names[0]} wasn’t uploaded.` : `None of the ${total} files were uploaded.`) + why }
  return { kind: "failed", text: `${failed} of ${total} files weren’t uploaded.` + why }
}

type Listing = { status: "loading" } | { status: "error"; message: string } | { status: "ready"; crewId: string | null; crewName?: string | null; tree: TreeNode[] }

/** P9: the crew folder as a tree with collapse and sizes; "+" adds a file to the message; a drop uploads into the folder. */
export function V5FilesTab({ agentId, workspaceId, onAddFileToMessage }: { agentId: string; workspaceId: string | null; onAddFileToMessage: (file: V5PanelFile) => void }) {
  const { nonce, retry } = useRetry()
  const [listing, setListing] = useState<Listing>({ status: "loading" })
  const [open, setOpen] = useState<Set<string>>(new Set())
  const [loadingDirs, setLoadingDirs] = useState<Set<string>>(new Set())
  const [dropTarget, setDropTarget] = useState<string | null>(null)
  const [uploading, setUploading] = useState(0)
  const [status, setStatus] = useState<FilesStatus>(null)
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
      const agent: { crew_id?: string | null; crew_name?: string | null } = await agentResponse.json()
      const crewId = agent?.crew_id ?? null
      if (!crewId) { if (gen === generation.current) setListing({ status: "ready", crewId: null, tree: [] }); return }
      const filesResponse = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/files?workspace_id=${ws}`, { signal: controller.signal })
      if (!filesResponse.ok) throw httpError(filesResponse.status)
      const rows: FileEntry[] | null = await filesResponse.json()
      if (gen === generation.current) setListing({ status: "ready", crewId, crewName: agent?.crew_name, tree: buildTopLevelTree(rows ?? []) })
    })().catch((error: unknown) => {
      if (controller.signal.aborted || gen !== generation.current) return
      setListing({ status: "error", message: scopeErrorMessage(error) })
    })
    return () => controller.abort()
  }, [agentId, workspaceId, nonce])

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
    const results = await Promise.allSettled(files.map(file => uploadToCrewFolder({ workspaceId, crewId, folder, file })))
    setUploading(n => n - files.length)
    const rejected = results.filter((r): r is PromiseRejectedResult => r.status === "rejected")
    // One cause, one message: when every refusal has the same reason, say it once.
    const causes = [...new Set(rejected.map(r => scopeErrorMessage(r.reason)))]
    setStatus(dropStatus(files.map(f => f.name), rejected.length, causes.length === 1 ? causes[0] : undefined))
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

  const rows = (nodes: TreeNode[], depth: number): React.ReactNode => nodes.map(node => {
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
    return <li key={node.path} role="treeitem" aria-selected={false} className="group/file flex items-center gap-1 rounded-md hover:bg-accent">
      <span style={{ paddingLeft: 26 + depth * 14 }} className="flex min-w-0 flex-1 items-center gap-2 py-1.5 text-body">
        <FileIcon name={node.name} /><span className="min-w-0 flex-1 truncate">{node.name}</span>
        <small className="shrink-0 text-micro text-muted-foreground">{formatFileSize(node.size)}</small>
      </span>
      <button type="button" aria-label={`Add ${node.name} to your message`} title="Add to chat" data-testid="v5-file-add"
        onClick={() => onAddFileToMessage({ path: node.path, name: node.name, size: node.size, crewId })}
        className="mr-1 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground outline-none hover:bg-background hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
        <Plus className="size-3.5" aria-hidden />
      </button>
    </li>
  })

  return <div className={cn("min-h-full p-3", dropTarget === "" && "bg-primary/5")}
    onDragOver={event => dragOver(event, "")} onDragLeave={() => setDropTarget(t => t === "" ? null : t)} onDrop={event => void drop(event, "")}>
    <nav aria-label="Folder" className="mx-1 mb-2.5"><p className="flex items-center gap-1.5 text-label text-muted-foreground"><Users className="size-3.5" aria-hidden />{listing.crewName || "Crew"}<span aria-hidden className="opacity-60">/</span><span className="text-foreground">workspace</span></p></nav>
    {listing.tree.length === 0 ? <p className="mx-1 text-xs text-muted-foreground">The crew folder is empty.</p>
      : <ul role="tree" aria-label="Crew files">{rows(listing.tree, 0)}</ul>}
    <p data-testid="v5-files-status" data-state={status?.kind ?? "idle"} className={cn("mx-1 mt-3 flex items-start gap-1.5 text-xs", status?.kind === "failed" ? "text-destructive" : "text-muted-foreground")}
      role={status?.kind === "failed" ? "alert" : "status"}>
      {uploading > 0 || status?.kind === "uploading" ? <><Spinner className="mt-px size-3 shrink-0" />{status?.text ?? "Uploading…"}</>
        : status?.kind === "done" ? <><Check className="mt-px size-3 shrink-0 text-success" aria-hidden />{status.text}</>
        : status?.kind === "failed" ? <><AlertCircle className="mt-px size-3 shrink-0" aria-hidden />{status.text}</>
        : <><Upload className="mt-px size-3 shrink-0" aria-hidden />Drop files here to put them in the crew folder.</>}
    </p>
  </div>
}
