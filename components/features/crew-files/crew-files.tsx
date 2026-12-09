"use client"

import { useCallback, useEffect, useMemo, useRef, useState, type ChangeEvent, type DragEvent, type KeyboardEvent as ReactKeyboardEvent, type MouseEvent as ReactMouseEvent } from "react"
import { AlertCircle, ArrowLeft, Bot, Check, ChevronRight, Download, Expand, File, Folder, FolderPlus, Lock, MessageSquare, MoreHorizontal, RotateCcw, Search, Share2, SlidersHorizontal, Trash2, Upload, Users, X } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { Segmented } from "@/components/ui/segmented"
import { cn } from "@/lib/utils"
import { fileErrorMessage, FileRequestError } from "@/lib/crew-files/errors"
import { crewContentPath } from "@/lib/crew-files/paths"
import { uploadCrewFile, UploadConflict, type UploadOutcome } from "@/lib/crew-files/upload"
import {
  cliAddress, createGrant, fileActivity, keepBothName, listFolder, listGrants, listTrash, makeFolder, moveItem,
  parentKey, purgeItem, restoreItem, revokeGrant, trashItem,
  type CrewFileItem, type FileAction, type FileEvent, type FileGrant, type TrashEntry,
} from "@/lib/crew-files/api"
import { apiFetch } from "@/lib/api-fetch"

import { FileWorkspace } from "@/components/features/chat/files/file-workspace"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"

import { fileKindIcon } from "./file-kind"
import { buildPlaces, crumbs, placeOf, type Place, type PlaceId } from "./places"
import { uploadStatus } from "./status"

/** A file handed to the chat composer or the chat's preview pane. */
export interface CrewFileRef { path: string; name: string; size: number; crewId: string }

export interface CrewFilesProps {
  workspaceId: string
  crewId: string
  crewName?: string | null
  crewSlug?: string | null
  /** The agent whose chat or page this is; gives This chat, home and Runs. */
  agentSlug?: string | null
  agentName?: string | null
  agentId?: string | null
  chatId?: string | null
  /** Wide: places, list and detail side by side (dock, tab). Narrow: the chat side panel. */
  layout: "wide" | "narrow"
  initialPlace?: PlaceId
  onAddToChat?: (file: CrewFileRef) => void
  /** Narrow only: the chat shows the preview in its own document area. */
  onPreviewFile?: (file: CrewFileRef, opener: HTMLButtonElement) => void
  /** Narrow only: open the wide explorer. */
  onExpand?: () => void
}

type Status = { kind: "busy" | "done" | "failed" | "hint"; text: string } | null

type Conflict = { file: File; folder: string; etag?: string }

type Dialog =
  | { kind: "new-folder" }
  | { kind: "rename"; item: CrewFileItem }
  | { kind: "move"; item: CrewFileItem }
  | { kind: "share"; item: CrewFileItem }
  | null

type MenuState = { item: CrewFileItem; x: number; y: number; opener: HTMLElement | null } | null

const has = (item: { actions: FileAction[] } | null | undefined, a: FileAction) => !!item?.actions.includes(a)

function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`
  return `${(bytes / 1024 / 1024 / 1024).toFixed(1)} GB`
}

function formatWhen(iso?: string): string {
  if (!iso) return ""
  const t = Date.parse(iso)
  if (Number.isNaN(t)) return ""
  const diff = Date.now() - t
  if (diff < 60_000) return "just now"
  if (diff < 3_600_000) return `${Math.round(diff / 60_000)} min ago`
  if (diff < 86_400_000) return `${Math.round(diff / 3_600_000)} h ago`
  return new Date(t).toLocaleDateString()
}

const WORKBOOK = /\.(xlsx|xlsm)$/i

/**
 * The crew file explorer (D4): one component for the chat side panel
 * (narrow) and the Crews dock and Files tab (wide). Places on the left say
 * where a file lives and who sees it; the server's per-item actions decide
 * every button, menu entry and drop.
 */
export function CrewFiles(props: CrewFilesProps) {
  const { workspaceId, crewId, layout } = props
  const narrow = layout === "narrow"
  const [agents, setAgents] = useState<string[]>([])
  const places = useMemo(() => buildPlaces({ crewId, crewName: props.crewName, agentSlug: props.agentSlug, agentName: props.agentName, chatId: props.chatId, agents }),
    [crewId, props.crewName, props.agentSlug, props.agentName, props.chatId, agents])
  const [placeId, setPlaceId] = useState<PlaceId>(props.initialPlace ?? (props.agentSlug ? "home" : "shared"))
  const place = places.find(p => p.id === placeId) ?? places[0]
  const [folder, setFolder] = useState(place.root)
  const [items, setItems] = useState<CrewFileItem[] | null>(null)
  const [folderActions, setFolderActions] = useState<FileAction[] | null>(null)
  const [listError, setListError] = useState<string | null>(null)
  const [trash, setTrash] = useState<TrashEntry[] | null>(null)
  const [activity, setActivity] = useState<FileEvent[]>([])
  const [selected, setSelected] = useState<string | null>(null)
  const [focusIndex, setFocusIndex] = useState(0)
  const [query, setQuery] = useState("")
  const [searchAll, setSearchAll] = useState(false)
  const [searchHits, setSearchHits] = useState<CrewFileItem[] | null>(null)
  const [status, setStatus] = useState<Status>(null)
  const [uploading, setUploading] = useState(0)
  const [dropOn, setDropOn] = useState<string | null>(null)
  const [conflicts, setConflicts] = useState<Conflict[]>([])
  const [viewMenu, setViewMenu] = useState(false)
  const [applyAll, setApplyAll] = useState(false)
  const [dialog, setDialog] = useState<Dialog>(null)
  const [menu, setMenu] = useState<MenuState>(null)
  const [nonce, setNonce] = useState(0)
  const [failedFiles, setFailedFiles] = useState<{ folder: string; files: File[] } | null>(null)
  const [writeRefused, setWriteRefused] = useState(false)
  const [showHidden, setShowHidden] = useState(false)
  const rowRefs = useRef(new Map<string, HTMLButtonElement>())
  const returnFocus = useRef<string | null>(null)
  const picker = useRef<HTMLInputElement>(null)
  const generation = useRef(0)
  const refresh = useCallback(() => setNonce(n => n + 1), [])

  // The crew's agents: their homes are places only when no agent is in view.
  useEffect(() => {
    if (props.agentSlug) { setAgents([]); return }
    const controller = new AbortController()
    listFolder({ workspaceId, crewId, folderKey: "", signal: controller.signal })
      .then(listing => setAgents(listing.items.filter(i => i.is_dir && !i.name.startsWith(".") && i.place === "agent_home").map(i => i.name).sort()))
      .catch(() => setAgents([]))
    return () => controller.abort()
  }, [workspaceId, crewId, props.agentSlug])

  const goPlace = useCallback((id: PlaceId) => {
    const next = places.find(p => p.id === id)
    if (!next) return
    setPlaceId(id)
    setFolder(next.root)
    setSelected(null)
    setQuery("")
    setSearchHits(null)
    setMenu(null)
  }, [places])

  // The folder's listing, or the trash.
  useEffect(() => {
    const controller = new AbortController()
    const gen = ++generation.current
    setListError(null)
    setWriteRefused(false)
    if (place.id === "trash") {
      setItems(null)
      listTrash({ workspaceId, crewId, signal: controller.signal })
        .then(entries => { if (gen === generation.current) setTrash(entries) })
        .catch(error => { if (gen === generation.current && !controller.signal.aborted) setListError(fileErrorMessage(error)) })
      return () => controller.abort()
    }
    setItems(null)
    listFolder({ workspaceId, crewId, folderKey: folder, signal: controller.signal })
      .then(listing => {
        if (gen !== generation.current) return
        const hidden = folder === place.root ? new Set(place.hidden ?? []) : new Set<string>()
        setItems(listing.items.filter(i => !(i.is_dir && hidden.has(i.name.toLowerCase()))))
        setFolderActions(listing.folderActions)
      })
      .catch(error => {
        if (gen !== generation.current || controller.signal.aborted) return
        // A home nobody wrote into yet has no folder: empty, not an error.
        if (error instanceof FileRequestError && error.status === 404 && folder === place.root) { setItems([]); setFolderActions(null); return }
        setListError(fileErrorMessage(error))
      })
    fileActivity({ workspaceId, crewId, key: place.root || undefined, signal: controller.signal })
      .then(events => { if (gen === generation.current) setActivity(events) })
      .catch(() => { if (gen === generation.current) setActivity([]) })
    return () => controller.abort()
  }, [workspaceId, crewId, folder, place, nonce])

  // Search: this place's folder by name, or every place the server lets the caller read.
  useEffect(() => {
    const text = query.trim().toLowerCase()
    if (!text || place.id === "trash") { setSearchHits(null); return }
    if (!searchAll) { setSearchHits((items ?? []).filter(i => i.name.toLowerCase().includes(text))); return }
    const controller = new AbortController()
    const roots = [...new Set([place.root, ...places.filter(p => p.root && p.id !== "trash").map(p => p.root)])]
    Promise.all(roots.map(root => listFolder({ workspaceId, crewId, folderKey: root, recursive: true, signal: controller.signal }).then(l => l.items).catch(() => [] as CrewFileItem[])))
      .then(lists => {
        const seen = new Set<string>()
        const hits = lists.flat().filter(i => i.name.toLowerCase().includes(text) && !seen.has(i.path) && seen.add(i.path))
        setSearchHits(hits)
      })
    return () => controller.abort()
  }, [query, searchAll, items, place, places, workspaceId, crewId])

  const lastBy = useMemo(() => {
    const map = new Map<string, FileEvent>()
    for (const ev of activity) {
      const key = ev.to ?? ev.path
      if (!map.has(key)) map.set(key, ev)
    }
    return map
  }, [activity])

  const rows = useMemo(() => {
    const list = (searchHits ?? items ?? []).filter(i => showHidden || !i.name.startsWith("."))
    return [...list].sort((a, b) => (a.is_dir === b.is_dir ? a.name.localeCompare(b.name) : a.is_dir ? -1 : 1))
  }, [items, searchHits, showHidden])

  const selectedItem = rows.find(r => r.path === selected) ?? null
  const canWriteHere = !writeRefused && !place.runtimeOnly && place.id !== "trash" && (folderActions ? folderActions.includes("write") : rows.some(r => has(r, "write")))
  const readOnly = place.id !== "trash" && !canWriteHere

  // Keep keyboard focus on the row it was on after a list change.
  useEffect(() => {
    if (focusIndex >= rows.length && rows.length) setFocusIndex(rows.length - 1)
  }, [rows.length, focusIndex])

  const focusRow = (index: number) => {
    const row = rows[index]
    if (!row) return
    setFocusIndex(index)
    rowRefs.current.get(row.path)?.focus()
  }

  const openItem = (item: CrewFileItem, opener?: HTMLButtonElement | null) => {
    if (item.is_dir) {
      const target = placeOf(places, item.path)
      if (target && target.id !== place.id) setPlaceId(target.id)
      setFolder(item.path)
      setSelected(null)
      setQuery("")
      setFocusIndex(0)
      return
    }
    returnFocus.current = item.path
    setSelected(item.path)
    if (narrow && props.onPreviewFile && opener) props.onPreviewFile(fileRef(item), opener)
  }

  const fileRef = (item: CrewFileItem): CrewFileRef => ({ path: crewContentPath(crewId, item.path) ?? item.path, name: item.name, size: item.size, crewId })

  const closeDetail = () => {
    setSelected(null)
    const key = returnFocus.current
    if (key) requestAnimationFrame(() => rowRefs.current.get(key)?.focus())
  }

  const say = (text: string, kind: NonNullable<Status>["kind"] = "done") => setStatus({ kind, text })
  const fail = (error: unknown, prefix = "") => setStatus({ kind: "failed", text: `${prefix}${fileErrorMessage(error)}` })

  // ── Operations ───────────────────────────────────────────────────────────
  const trashOne = async (item: CrewFileItem) => {
    if (!has(item, "organize")) return
    try {
      await trashItem({ workspaceId, crewId, key: item.path })
      say(`${item.name} is in the trash. Restore it from Trash.`)
      if (selected === item.path) setSelected(null)
      refresh()
    } catch (error) { fail(error, `${item.name} wasn’t moved to the trash: `) }
  }

  const copyTo = async (item: CrewFileItem, folderKey: string, label: string) => {
    try {
      const taken = new Set(folderKey === folder ? rows.map(r => r.name) : [])
      let name = item.name
      try {
        await moveItem({ workspaceId, crewId, from: item.path, to: `${folderKey}/${name}`, copy: true })
      } catch (error) {
        if (!(error instanceof FileRequestError && error.status === 409)) throw error
        name = keepBothName(item.name, taken.size ? taken : new Set([item.name]))
        await moveItem({ workspaceId, crewId, from: item.path, to: `${folderKey}/${name}`, copy: true })
      }
      say(`${name} is copied to ${label}.${place.id === "chat" ? " The original stays in this chat." : ""}`)
      refresh()
    } catch (error) { fail(error, `${item.name} wasn’t copied: `) }
  }

  const duplicate = (item: CrewFileItem) => {
    const taken = new Set(rows.map(r => r.name))
    void (async () => {
      try {
        const name = keepBothName(item.name, taken)
        await moveItem({ workspaceId, crewId, from: item.path, to: `${parentKey(item.path)}/${name}`, copy: true })
        say(`${name} is a copy of ${item.name}.`)
        refresh()
      } catch (error) { fail(error, `${item.name} wasn’t duplicated: `) }
    })()
  }

  // ── Upload with conflicts ────────────────────────────────────────────────
  const upload = async (files: File[], target: string) => {
    if (!files.length) return
    const label = target === place.root ? place.label : `the ${target.split("/").pop()} folder`
    setUploading(n => n + files.length)
    setFailedFiles(null)
    setStatus({ kind: "busy", text: files.length === 1 ? `Uploading ${files[0].name} to ${label}…` : `Uploading ${files.length} files to ${label}…` })
    const outcome: UploadOutcome = { succeeded: [], staged: [], failed: [] }
    const clashes: Conflict[] = []
    await Promise.all(files.map(async file => {
      try {
        const result = await uploadCrewFile({ workspaceId, crewId, folderKey: target, file, onConflict: "ask" })
        outcome.succeeded.push(file)
        if (result === "staged") outcome.staged.push(file)
      } catch (error) {
        if (error instanceof UploadConflict) clashes.push({ file, folder: target, etag: error.etag })
        else outcome.failed.push({ file, message: fileErrorMessage(error), status: error instanceof FileRequestError ? error.status : 0 })
      }
    }))
    setUploading(n => n - files.length)
    setConflicts(c => [...c, ...clashes])
    // A refusal from the server is its answer: this folder is read-only for now.
    if (outcome.failed.some(f => f.status === 403)) setWriteRefused(true)
    const retryable = outcome.failed.filter(f => f.status !== 403 && f.status !== 413 && f.status !== 400).map(f => f.file)
    if (retryable.length) setFailedFiles({ folder: target, files: retryable })
    const answered = outcome.succeeded.length + outcome.failed.length
    if (answered) {
      const result = uploadStatus(outcome, label, props.agentName || "the agent")
      const extra = clashes.length ? ` ${clashes.length === 1 ? clashes[0].file.name : `${clashes.length} files`} already exist${clashes.length === 1 ? "s" : ""} there.` : ""
      setStatus(result ? { kind: result.kind === "failed" ? "failed" : "done", text: result.text + extra } : null)
    } else if (clashes.length) setStatus({ kind: "hint", text: `${clashes.length === 1 ? clashes[0].file.name : `${clashes.length} files`} already exist${clashes.length === 1 ? "s" : ""} there.` })
    if (outcome.succeeded.length) refresh()
  }

  const resolveConflict = async (choice: "replace" | "keep" | "skip") => {
    const batch = applyAll ? conflicts : conflicts.slice(0, 1)
    setConflicts(c => c.slice(batch.length))
    if (choice === "skip") { say(`Skipped ${batch.map(c => c.file.name).join(", ")}.`); return }
    const taken = new Set(rows.map(r => r.name))
    const done: string[] = []
    const notReplaced: Conflict[] = []
    let failed = false
    for (const c of batch) {
      // Replace needs the version that was seen; a name held by a folder has none.
      if (choice === "replace" && !c.etag) { notReplaced.push(c); continue }
      try {
        if (choice === "replace") await uploadCrewFile({ workspaceId, crewId, folderKey: c.folder, file: c.file, onConflict: "replace", etag: c.etag })
        else {
          const name = keepBothName(c.file.name, taken)
          taken.add(name)
          await uploadCrewFile({ workspaceId, crewId, folderKey: c.folder, file: c.file, name, onConflict: "ask" })
        }
        done.push(c.file.name)
      } catch (error) {
        failed = true
        fail(error, `${c.file.name}: `)
        if (error instanceof FileRequestError && error.status === 412) setStatus({ kind: "failed", text: `${c.file.name} changed since you looked at it. Open it again before replacing it.` })
        continue
      }
    }
    if (notReplaced.length) {
      // Back in the queue: the person still chooses Keep both or Skip for these.
      setConflicts(c => [...notReplaced, ...c])
      setStatus({ kind: "failed", text: `${notReplaced.map(c => c.file.name).join(", ")} not replaced: something other than a file has ${notReplaced.length === 1 ? "that name" : "those names"}. Keep both or skip.` })
    } else if (done.length && !failed) say(choice === "replace" ? `Replaced ${done.join(", ")}.` : `Kept both: ${done.join(", ")} saved under a new name.`)
    setApplyAll(false)
    refresh()
  }

  // ── Drag and drop ────────────────────────────────────────────────────────
  const dropTargetFor = (item: CrewFileItem | null): { key: string; ok: boolean } => {
    if (item?.is_dir) return { key: item.path, ok: has(item, "write") }
    return { key: folder, ok: canWriteHere && place.id !== "trash" }
  }
  const onDragOver = (event: DragEvent, item: CrewFileItem | null) => {
    if (![...(event.dataTransfer?.types ?? [])].includes("Files")) return
    event.stopPropagation()
    const target = dropTargetFor(item)
    if (!target.ok) {
      if (event.dataTransfer) event.dataTransfer.dropEffect = "none"
      setDropOn(null)
      setStatus({ kind: "hint", text: place.runtimeOnly ? "Run records are written by the runtime only." : "Read-only: you can open and download files here, not upload." })
      return
    }
    event.preventDefault()
    if (dropOn !== target.key) setDropOn(target.key)
  }
  const onDrop = (event: DragEvent, item: CrewFileItem | null) => {
    event.preventDefault()
    event.stopPropagation()
    setDropOn(null)
    const target = dropTargetFor(item)
    if (!target.ok) return
    void upload([...(event.dataTransfer?.files ?? [])], target.key)
  }
  const picked = (event: ChangeEvent<HTMLInputElement>) => {
    const files = [...(event.target.files ?? [])]
    event.target.value = ""
    void upload(files, folder)
  }

  // ── Keyboard ─────────────────────────────────────────────────────────────
  const onListKey = (event: ReactKeyboardEvent) => {
    const row = rows[focusIndex]
    switch (event.key) {
      case "ArrowDown": event.preventDefault(); focusRow(Math.min(rows.length - 1, focusIndex + 1)); break
      case "ArrowUp":
        event.preventDefault()
        if (event.altKey && folder !== place.root) { setFolder(parentKey(folder)); break }
        focusRow(Math.max(0, focusIndex - 1)); break
      case "Home": event.preventDefault(); focusRow(0); break
      case "End": event.preventDefault(); focusRow(rows.length - 1); break
      case "Enter": if (row) { event.preventDefault(); openItem(row, rowRefs.current.get(row.path)) } break
      case "F2": if (row && has(row, "organize")) { event.preventDefault(); setDialog({ kind: "rename", item: row }) } break
      case "Delete": if (row && has(row, "organize")) { event.preventDefault(); void trashOne(row) } break
      case "Escape":
        if (menu) setMenu(null)
        else if (selected) closeDetail()
        else if (query) setQuery("")
        break
      case "ContextMenu":
        if (row) { event.preventDefault(); const r = rowRefs.current.get(row.path)?.getBoundingClientRect(); setMenu({ item: row, x: r?.left ?? 0, y: r?.bottom ?? 0, opener: rowRefs.current.get(row.path) ?? null }) }
        break
    }
  }

  const openMenu = (event: ReactMouseEvent, item: CrewFileItem) => {
    event.preventDefault()
    setMenu({ item, x: event.clientX, y: event.clientY, opener: event.currentTarget as HTMLElement })
  }

  // ── Render ───────────────────────────────────────────────────────────────
  const by = (item: CrewFileItem) => {
    const ev = lastBy.get(item.path)
    if (!ev) return "unknown"
    return ev.actor_kind === "agent" ? ev.actor || "agent" : ev.actor_name || "a person"
  }
  const isNew = (item: CrewFileItem) => {
    const ev = lastBy.get(item.path)
    return !!ev && ev.actor_kind === "agent" && Date.now() - Date.parse(ev.at) < 86_400_000
  }

  const placeList = (
    <nav aria-label="Places" className={cn(narrow ? "" : "w-48 shrink-0 border-r p-2")}>
      {narrow
        ? <Segmented<PlaceId> ariaLabel="Place" size="xs" fill value={place.id} onChange={goPlace}
          options={places.map(p => ({ value: p.id, label: p.short, icon: placeIcon(p), title: `${p.label} · visible to ${p.who}` }))} />
        : <ul className="space-y-0.5">
          {places.map(p => <li key={p.id}>
            <button type="button" onClick={() => goPlace(p.id)} aria-current={p.id === place.id ? "page" : undefined} data-testid={`crew-files-place-${p.id}`}
              className={cn("flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring",
                p.id === place.id && "bg-accent font-medium")}>
              {(() => { const Icon = placeIcon(p); return <Icon className="size-3.5" aria-hidden /> })()}
              <span className="min-w-0 flex-1 truncate">{p.label}</span>
            </button>
          </li>)}
        </ul>}
    </nav>
  )

  const iconButton = "grid size-8 shrink-0 place-items-center rounded-md border text-muted-foreground hover:bg-accent hover:text-foreground"
  const toolbar = (
    <div className="flex items-center gap-1.5">
      <label className="relative flex min-w-0 flex-1 items-center">
        <Search className="pointer-events-none absolute left-2.5 size-3.5 text-muted-foreground" aria-hidden />
        <input type="search" value={query} onChange={e => setQuery(e.target.value)} placeholder={searchAll ? "Search all places" : `Search ${narrow ? place.short : place.label}`}
          aria-label="Search files" className="h-8 w-full min-w-0 rounded-md border bg-background py-1 pl-8 pr-2 text-sm" />
      </label>
      {place.id !== "trash" && (canWriteHere
        ? <>
          <input ref={picker} type="file" multiple hidden onChange={picked} data-testid="crew-files-picker" />
          <button type="button" onClick={() => picker.current?.click()} aria-label="Upload" title="Upload files"
            className={narrow ? iconButton : "inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md border px-2.5 text-xs hover:bg-accent"}>
            <Upload className="size-3.5" aria-hidden />{!narrow && "Upload"}</button>
          <button type="button" onClick={() => setDialog({ kind: "new-folder" })} aria-label="New folder" title="New folder"
            className={narrow ? iconButton : "inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md border px-2.5 text-xs hover:bg-accent"}>
            <FolderPlus className="size-3.5" aria-hidden />{!narrow && "New folder"}</button>
        </>
        : <span data-testid="crew-files-readonly" title="You can open and download files here, not change them."
          className="inline-flex h-8 shrink-0 items-center gap-1 rounded-md bg-muted px-2 text-xs text-muted-foreground">
          <Lock className="size-3" aria-hidden />Read-only</span>)}
      <div className="relative">
        <button type="button" onClick={e => { e.stopPropagation(); setViewMenu(v => !v) }} aria-label="View options" aria-expanded={viewMenu} aria-haspopup="true" title="View options"
          className={cn(iconButton, (searchAll || showHidden) && "text-foreground")}><SlidersHorizontal className="size-3.5" aria-hidden /></button>
        {viewMenu && <div role="group" aria-label="View options" onClick={e => e.stopPropagation()}
          className="absolute right-0 top-9 z-20 w-56 space-y-1 rounded-md border bg-popover p-2 text-xs shadow-md">
          <label className="flex items-center gap-2 rounded px-1 py-1 hover:bg-accent">
            <input type="checkbox" checked={searchAll} onChange={e => setSearchAll(e.target.checked)} className="size-3.5" />Search all places</label>
          <label className="flex items-center gap-2 rounded px-1 py-1 hover:bg-accent">
            <input type="checkbox" checked={showHidden} onChange={e => setShowHidden(e.target.checked)} className="size-3.5" />Show hidden files</label>
        </div>}
      </div>
      {narrow && props.onExpand && <button type="button" onClick={props.onExpand} aria-label="Open the full file explorer" title="Expand" className={iconButton}>
        <Expand className="size-3.5" aria-hidden /></button>}
    </div>
  )

  const breadcrumb = place.id === "trash" ? null : (
    <nav aria-label="Folder" className="flex min-w-0 flex-1 flex-wrap items-center gap-1 text-xs text-muted-foreground">
      {crumbs(place, folder).map((c, i, all) => <span key={c.key} className="flex items-center gap-1">
        {i > 0 && <ChevronRight className="size-3" aria-hidden />}
        {i === all.length - 1 ? <span className="text-foreground" aria-current="location">{c.label}</span>
          : <button type="button" onClick={() => setFolder(c.key)} className="hover:underline">{c.label}</button>}
      </span>)}
    </nav>
  )

  const list = place.id === "trash"
    ? <TrashList entries={trash} error={listError} workspaceId={workspaceId} crewId={crewId} onChanged={refresh} say={say} fail={fail} />
    : listError ? <div role="alert" className="space-y-2 p-3 text-sm"><p className="flex items-start gap-1.5 text-destructive"><AlertCircle className="mt-0.5 size-3.5" aria-hidden />This folder couldn’t be listed: {listError}</p>
      <button type="button" onClick={refresh} className="rounded-md border px-2 py-1 text-xs hover:bg-accent">Try again</button></div>
    : items === null ? <p role="status" className="flex items-center gap-2 p-3 text-xs text-muted-foreground"><Spinner className="size-3" />Loading…</p>
    : rows.length === 0 ? <p className="p-3 text-sm text-muted-foreground">{query ? `Nothing matches “${query}”${searchAll ? " in any place" : ` in ${place.label}`}.` : "This folder is empty."}{!query && canWriteHere ? " Drop files here or use Upload." : ""}</p>
    : <div role="grid" aria-label={`${place.label} files`} aria-rowcount={rows.length} onKeyDown={onListKey} data-testid="crew-files-list">
      {!narrow && <div role="row" className="grid grid-cols-[1fr_7rem_7rem_5rem] gap-2 border-b px-2 py-1 text-micro uppercase text-muted-foreground">
        <span role="columnheader">Name</span><span role="columnheader">Modified</span><span role="columnheader">By</span><span role="columnheader" className="text-right">Size</span></div>}
      {rows.map((item, index) => {
        const Icon = item.is_dir ? Folder : fileKindIcon(item.name)
        return <div role="row" key={item.path} aria-selected={selected === item.path} data-path={item.path}
          onDragOver={e => onDragOver(e, item.is_dir ? item : null)} onDrop={e => onDrop(e, item.is_dir ? item : null)}
          onContextMenu={e => openMenu(e, item)}
          className={cn("group flex items-center rounded-md hover:bg-accent", selected === item.path && "bg-accent", dropOn === item.path && "ring-1 ring-primary/50 bg-primary/10")}>
          <button type="button" role="gridcell" tabIndex={index === focusIndex ? 0 : -1}
            ref={el => { if (el) rowRefs.current.set(item.path, el); else rowRefs.current.delete(item.path) }}
            onClick={e => { setFocusIndex(index); openItem(item, e.currentTarget) }} onFocus={() => setFocusIndex(index)}
            className={cn("min-w-0 flex-1 items-center gap-2 px-2 py-1.5 text-left text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring",
              narrow ? "flex" : "grid grid-cols-[1fr_7rem_7rem_5rem]")}>
            <span className="flex min-w-0 items-center gap-2">
              <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="truncate">{item.name}</span>
              {isNew(item) && <small className="rounded bg-primary/10 px-1 text-micro text-primary">New</small>}
              {item.pending && <small data-testid="crew-files-pending" title="Saved. The crew is idle, so the agent sees this file when the crew next starts." className="rounded bg-muted px-1 text-micro text-muted-foreground">Waiting for agent</small>}
              {searchHits && <small className="truncate text-micro text-muted-foreground">{placeOf(places, item.path)?.label}</small>}
            </span>
            {narrow && !item.is_dir && <span className="ml-auto shrink-0 pl-2 text-micro tabular-nums text-muted-foreground">{formatSize(item.size)}</span>}
            {!narrow && <><span className="text-xs text-muted-foreground">{formatWhen(item.mod_time)}</span>
              <span className="truncate text-xs text-muted-foreground">{by(item)}</span>
              <span className="text-right text-xs text-muted-foreground">{item.is_dir ? "" : formatSize(item.size)}</span></>}
          </button>
          {!item.is_dir && props.onAddToChat && has(item, "read") && <button type="button" onClick={() => props.onAddToChat?.(fileRef(item))} aria-label={`Add ${item.name} to chat`} title="Add to chat"
            className="mr-0.5 hidden size-7 place-items-center rounded-md text-muted-foreground hover:bg-background group-hover:grid group-focus-within:grid">+</button>}
          <button type="button" aria-label={`More actions for ${item.name}`} aria-haspopup="menu" onClick={e => { const r = e.currentTarget.getBoundingClientRect(); setMenu({ item, x: r.left, y: r.bottom, opener: e.currentTarget }) }}
            className="mr-1 grid size-7 place-items-center rounded-md text-muted-foreground opacity-60 hover:bg-background group-hover:opacity-100"><MoreHorizontal className="size-3.5" aria-hidden /></button>
        </div>
      })}
    </div>

  const statusLine = <div role={status?.kind === "failed" ? "alert" : "status"} data-testid="crew-files-status" data-state={status?.kind ?? "idle"}
    className={cn("text-xs", status?.kind === "failed" ? "text-destructive" : "text-muted-foreground")}>
    {(uploading > 0 || status?.kind === "busy") ? <p className="flex items-center gap-1.5"><Spinner className="size-3" />{status?.text ?? "Working…"}</p>
      : status ? <p className="flex items-start gap-1.5">{status.kind === "done" ? <Check className="mt-0.5 size-3 text-success" aria-hidden /> : status.kind === "failed" ? <AlertCircle className="mt-0.5 size-3" aria-hidden /> : <Upload className="mt-0.5 size-3" aria-hidden />}{status.text}</p>
      : place.id !== "trash" && <p>{readOnly ? (place.runtimeOnly ? "Run records are written by the runtime only. Copy a file to an agent’s home to work on it." : "Read-only: you can open and download files here, not change them.") : `Drop files to upload to ${place.label}.`}</p>}
  </div>

  const retry = failedFiles && uploading === 0 && <button type="button" onClick={() => void upload(failedFiles.files, failedFiles.folder)}
    className="inline-flex items-center gap-1 self-start rounded-md border px-2 py-0.5 text-xs hover:bg-accent">
    <RotateCcw className="size-3" aria-hidden />Retry {failedFiles.files.length === 1 ? failedFiles.files[0].name : `the ${failedFiles.files.length} that failed`}</button>

  const conflict = conflicts[0]
  const conflictDialog = conflict && <div role="dialog" aria-modal="false" aria-labelledby="crew-files-conflict" className="rounded-md border bg-background p-3 text-sm shadow-sm" data-testid="crew-files-conflict">
    <p id="crew-files-conflict" className="font-medium">{conflict.file.name} already exists in this folder.</p>
    <p className="mt-0.5 text-xs text-muted-foreground">{conflict.etag ? "Replace overwrites the version that is there now. Keep both saves yours under a new name." : "Something other than a file has this name, so it can't be replaced. Keep both saves yours under a new name."}</p>
    <div className="mt-2 flex flex-wrap items-center gap-1.5">
      <button type="button" onClick={() => void resolveConflict("replace")} disabled={!conflict.etag && !applyAll} title={conflict.etag ? undefined : "Something other than a file has this name"} className="rounded-md border px-2 py-1 text-xs hover:bg-accent disabled:opacity-50">Replace</button>
      <button type="button" onClick={() => void resolveConflict("keep")} className="rounded-md border px-2 py-1 text-xs hover:bg-accent">Keep both</button>
      <button type="button" onClick={() => void resolveConflict("skip")} className="rounded-md border px-2 py-1 text-xs hover:bg-accent">Skip</button>
      {conflicts.length > 1 && <label className="ml-1 flex items-center gap-1 text-xs"><input type="checkbox" checked={applyAll} onChange={e => setApplyAll(e.target.checked)} className="size-3" />Apply to all {conflicts.length}</label>}
    </div>
  </div>

  const detail = selectedItem && !selectedItem.is_dir && (!narrow || !props.onPreviewFile) && <aside aria-label={`${selectedItem.name} details`} data-testid="crew-files-detail"
    className={cn("flex min-h-0 flex-col", narrow ? "absolute inset-0 z-10 bg-background" : "w-[22rem] shrink-0 border-l")}
    onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); closeDetail() } }}>
    <Detail item={selectedItem} props={props} place={placeOf(places, selectedItem.path) ?? place} onClose={closeDetail} say={say} fail={fail}
      onShare={() => setDialog({ kind: "share", item: selectedItem })} />
  </aside>

  return <div className={cn("relative flex h-full min-h-0 text-sm", narrow ? "flex-col gap-2 p-2" : "flex-row")}
    data-testid="crew-files" data-layout={layout}
    onDragOver={e => onDragOver(e, null)} onDragLeave={() => setDropOn(null)} onDrop={e => onDrop(e, null)}
    onClick={() => { if (menu) setMenu(null); if (viewMenu) setViewMenu(false) }}>
    {placeList}
    <section className={cn("flex min-h-0 min-w-0 flex-1 flex-col gap-2", !narrow && "p-2")}>
      {toolbar}
      <div className="flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-0.5 border-b pb-1.5">
        {breadcrumb ?? <span className="text-xs font-medium">{place.label}</span>}
        <p className="flex min-w-0 items-center gap-1 text-xs text-muted-foreground" data-testid="crew-files-audience">
          {place.runtimeOnly ? <Lock className="size-3 shrink-0" aria-hidden /> : <Users className="size-3 shrink-0" aria-hidden />}
          <span className="truncate">Visible to {place.who}</span></p>
      </div>
      {conflictDialog}
      {dialog && <OpDialog dialog={dialog} close={() => setDialog(null)} workspaceId={workspaceId} crewId={crewId} folder={folder} places={places}
        names={new Set(rows.map(r => r.name))} done={(text) => { say(text); setDialog(null); refresh() }} fail={fail} />}
      <div className="relative min-h-0 flex-1 overflow-auto">
        {list}
        {dropOn && <div aria-hidden className="pointer-events-none absolute inset-0 grid place-items-center rounded-md border-2 border-dashed border-primary/50 bg-primary/5 text-sm">
          <span className="rounded-md bg-background px-2 py-1 shadow-sm">Drop to upload to {dropOn === folder ? place.label : dropOn.split("/").pop()} · {place.audience}</span>
        </div>}
      </div>
      {statusLine}
      {retry}
    </section>
    {detail}
    {menu && <ContextMenu menu={menu} place={place} props={props} close={() => { setMenu(null); menu.opener?.focus() }}
      actions={{
        open: () => openItem(menu.item, menu.opener as HTMLButtonElement | null),
        addToChat: props.onAddToChat ? () => props.onAddToChat?.(fileRef(menu.item)) : undefined,
        rename: () => setDialog({ kind: "rename", item: menu.item }),
        move: () => setDialog({ kind: "move", item: menu.item }),
        duplicate: () => duplicate(menu.item),
        copyPath: () => { void navigator.clipboard?.writeText(crewContentPath(crewId, menu.item.path) ?? menu.item.path); say("Path copied.") },
        share: () => setDialog({ kind: "share", item: menu.item }),
        trash: () => void trashOne(menu.item),
        copyHome: props.agentSlug ? () => void copyTo(menu.item, `${crewId}/${props.agentSlug}`, `${props.agentName || props.agentSlug}’s home`) : undefined,
        copyShared: () => void copyTo(menu.item, `crews/${crewId}/shared`, `Crew shared · ${props.crewName || "this crew"}`),
      }} />}
  </div>
}

function ContextMenu({ menu, place, props, close, actions }: {
  menu: NonNullable<MenuState>
  place: Place
  props: CrewFilesProps
  close: () => void
  actions: Record<"open" | "rename" | "move" | "duplicate" | "copyPath" | "share" | "trash" | "copyShared", () => void> & { addToChat?: () => void; copyHome?: () => void }
}) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => { ref.current?.querySelector<HTMLButtonElement>("button")?.focus() }, [])
  const item = menu.item
  const entries: { label: string; run?: () => void; show: boolean }[] = [
    { label: "Open", run: actions.open, show: has(item, "read") },
    { label: "Add to chat", run: actions.addToChat, show: !item.is_dir && has(item, "read") && !!actions.addToChat },
    { label: "Download", show: !item.is_dir && has(item, "read") },
    { label: place.id === "runs" ? `Copy to ${props.agentName || props.agentSlug}’s home` : "", run: actions.copyHome, show: place.id === "runs" && !!actions.copyHome && has(item, "read") },
    { label: "Copy to Crew shared", run: actions.copyShared, show: place.id === "chat" && has(item, "read") },
    { label: "Rename", run: actions.rename, show: has(item, "organize") },
    { label: "Move to…", run: actions.move, show: has(item, "organize") },
    { label: "Duplicate", run: actions.duplicate, show: has(item, "read") && place.id !== "runs" && place.id !== "chat" },
    { label: "Copy path", run: actions.copyPath, show: true },
    { label: "Share…", run: actions.share, show: has(item, "share") },
    { label: "Move to Trash", run: actions.trash, show: has(item, "organize") },
  ]
  const download = `/api/v1/crews/${encodeURIComponent(props.crewId)}/files/download?workspace_id=${encodeURIComponent(props.workspaceId)}&path=${encodeURIComponent(crewContentPath(props.crewId, item.path) ?? item.path)}`
  const onKey = (e: ReactKeyboardEvent) => {
    const buttons = [...(ref.current?.querySelectorAll<HTMLElement>("[role=menuitem]") ?? [])]
    const i = buttons.indexOf(document.activeElement as HTMLElement)
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); close() }
    if (e.key === "ArrowDown") { e.preventDefault(); buttons[(i + 1) % buttons.length]?.focus() }
    if (e.key === "ArrowUp") { e.preventDefault(); buttons[(i - 1 + buttons.length) % buttons.length]?.focus() }
  }
  return <div ref={ref} role="menu" aria-label={`${item.name} actions`} onKeyDown={onKey} onClick={e => e.stopPropagation()} data-testid="crew-files-menu"
    style={{ position: "fixed", left: Math.min(menu.x, (typeof window === "undefined" ? 9999 : window.innerWidth) - 220), top: menu.y }}
    className="z-50 min-w-[12rem] rounded-md border bg-popover p-1 text-sm shadow-md">
    {entries.filter(e => e.show).map(e => e.label === "Download"
      ? <AuthenticatedDownload key="download" role="menuitem" href={download} download={item.name} onClick={() => close()}
        className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left outline-none hover:bg-accent focus-visible:bg-accent"><Download className="size-3.5" aria-hidden />Download</AuthenticatedDownload>
      : <button key={e.label} type="button" role="menuitem" onClick={() => { close(); e.run?.() }}
        className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left outline-none hover:bg-accent focus-visible:bg-accent">{e.label}</button>)}
  </div>
}

function Detail({ item, props, place, onClose, say, fail, onShare }: {
  item: CrewFileItem
  props: CrewFilesProps
  place: Place
  onClose: () => void
  say: (text: string) => void
  fail: (error: unknown, prefix?: string) => void
  onShare: () => void
}) {
  const { workspaceId, crewId } = props
  const [events, setEvents] = useState<FileEvent[] | null>(null)
  const [grants, setGrants] = useState<FileGrant[] | null>(null)
  const [opening, setOpening] = useState(false)
  useEffect(() => {
    const controller = new AbortController()
    setEvents(null)
    fileActivity({ workspaceId, crewId, key: item.path, signal: controller.signal }).then(setEvents).catch(() => setEvents([]))
    if (has(item, "share")) listGrants({ workspaceId, crewId, key: item.path, signal: controller.signal }).then(setGrants).catch(() => setGrants(null))
    else setGrants(null)
    return () => controller.abort()
  }, [workspaceId, crewId, item])
  const content = crewContentPath(crewId, item.path) ?? item.path
  const download = `/api/v1/crews/${encodeURIComponent(crewId)}/files/download?workspace_id=${encodeURIComponent(workspaceId)}&path=${encodeURIComponent(content)}`
  const openInGridCraft = async () => {
    setOpening(true)
    try {
      const bytes = await (await apiFetch(download)).blob()
      const file = new globalThis.File([bytes], item.name)
      const { importWorkbookFile } = await import("./open-in-craft")
      const pageId = await importWorkbookFile(workspaceId, file, props.chatId ?? undefined)
      window.location.assign(`/pages/craft/editor?page_id=${encodeURIComponent(pageId)}&workspace_id=${encodeURIComponent(workspaceId)}`)
    } catch (error) { fail(error, "It couldn’t be opened in GridCraft: ") } finally { setOpening(false) }
  }
  return <div className="flex min-h-0 flex-1 flex-col">
    <header className="flex items-center gap-2 border-b p-2">
      <button type="button" onClick={onClose} aria-label="Close details" className="grid size-7 place-items-center rounded-md hover:bg-accent">{props.layout === "narrow" ? <ArrowLeft className="size-3.5" aria-hidden /> : <X className="size-3.5" aria-hidden />}</button>
      <File className="size-3.5 text-muted-foreground" aria-hidden />
      <h3 className="min-w-0 flex-1 truncate text-sm font-medium">{item.name}</h3>
    </header>
    <div className="min-h-0 flex-1 space-y-3 overflow-auto p-2 text-xs">
      <div className="flex flex-wrap gap-1.5">
        {WORKBOOK.test(item.name) && <button type="button" onClick={() => void openInGridCraft()} disabled={opening} className="inline-flex items-center gap-1 rounded-md border px-2 py-1 hover:bg-accent">
          {opening ? <Spinner className="size-3" /> : <Folder className="size-3" aria-hidden />}Open in GridCraft</button>}
        {props.onAddToChat && <button type="button" onClick={() => { props.onAddToChat?.({ path: content, name: item.name, size: item.size, crewId }); say(`${item.name} is added to your message.`) }}
          className="inline-flex items-center gap-1 rounded-md border px-2 py-1 hover:bg-accent">+ Add to chat</button>}
        <AuthenticatedDownload href={download} download={item.name} className="inline-flex items-center gap-1 rounded-md border px-2 py-1 hover:bg-accent"><Download className="size-3" aria-hidden />Download</AuthenticatedDownload>
        {has(item, "share") && <button type="button" onClick={onShare} className="inline-flex items-center gap-1 rounded-md border px-2 py-1 hover:bg-accent"><Share2 className="size-3" aria-hidden />Share</button>}
      </div>
      <dl className="grid grid-cols-[5rem_1fr] gap-x-2 gap-y-1">
        <dt className="text-muted-foreground">Place</dt><dd>{place.label}</dd>
        <dt className="text-muted-foreground">Who sees it</dt><dd>{place.audience}{grants && grants.length ? `, and ${grants.length} ${grants.length === 1 ? "person" : "people"} it was shared with` : ""}</dd>
        <dt className="text-muted-foreground">Size</dt><dd>{formatSize(item.size)}</dd>
        {item.mod_time && <><dt className="text-muted-foreground">Modified</dt><dd>{new Date(item.mod_time).toLocaleString()}</dd></>}
      </dl>
      <div className="h-64 overflow-hidden rounded-md border">
        <FileWorkspace file={{ path: content, name: item.name, scope: { kind: "crew", crewId } }} agentId={props.agentId ?? ""} workspaceId={workspaceId}
          canEdit={has(item, "write")} readOnly={!has(item, "write")} onClose={onClose} />
      </div>
      <section aria-label="Activity">
        <h4 className="mb-1 font-medium">Activity</h4>
        {events === null ? <Spinner className="size-3" /> : events.length === 0 ? <p className="text-muted-foreground">Nothing recorded yet.</p>
          : <ul className="space-y-0.5">{events.slice(0, 20).map(ev => <li key={ev.id} className="text-muted-foreground">
            <span className="text-foreground">{ev.actor_kind === "agent" ? ev.actor || "agent" : ev.actor_name || "someone"}</span> {ev.action}{ev.to ? ` → ${ev.to.split("/").pop()}` : ""} · {ev.source} · {formatWhen(ev.at)}</li>)}</ul>}
      </section>
      <section aria-label="Command line">
        <h4 className="mb-1 font-medium">Command line</h4>
        <code className="block select-all rounded bg-muted px-2 py-1">crewship files get {cliAddress(crewId, item.path, props.crewSlug)} .</code>
      </section>
    </div>
  </div>
}

function TrashList({ entries, error, workspaceId, crewId, onChanged, say, fail }: {
  entries: TrashEntry[] | null
  error: string | null
  workspaceId: string
  crewId: string
  onChanged: () => void
  say: (text: string) => void
  fail: (error: unknown, prefix?: string) => void
}) {
  if (error) return <p role="alert" className="p-3 text-sm text-destructive">The trash couldn’t be listed: {error}</p>
  if (!entries) return <p role="status" className="flex items-center gap-2 p-3 text-xs text-muted-foreground"><Spinner className="size-3" />Loading…</p>
  if (!entries.length) return <p className="p-3 text-sm text-muted-foreground">The trash is empty.</p>
  const restore = async (entry: TrashEntry) => {
    try {
      await restoreItem({ workspaceId, crewId, id: entry.id })
      say(`${entry.name} is back where it was.`)
    } catch (e) {
      if (!(e instanceof FileRequestError && e.status === 409)) { fail(e, `${entry.name} wasn’t restored: `); return }
      // The name is taken now: keep both.
      try {
        const parent = parentKey(entry.original_path)
        const name = keepBothName(entry.name, new Set([entry.name]))
        await restoreItem({ workspaceId, crewId, id: entry.id, to: `${parent}/${name}` })
        say(`${entry.name} is restored as ${name}, because the name is taken.`)
      } catch (e2) { fail(e2, `${entry.name} wasn’t restored: `); return }
    }
    onChanged()
  }
  const purge = async (entry: TrashEntry) => {
    try { await purgeItem({ workspaceId, crewId, id: entry.id }); say(`${entry.name} is deleted for good.`); onChanged() } catch (e) { fail(e, `${entry.name} wasn’t deleted: `) }
  }
  return <ul aria-label="Trash" className="space-y-0.5" data-testid="crew-files-trash">
    {entries.map(entry => <li key={entry.id} className="flex items-center gap-2 rounded-md px-2 py-1.5 hover:bg-accent">
      {entry.is_dir ? <Folder className="size-3.5 text-muted-foreground" aria-hidden /> : <File className="size-3.5 text-muted-foreground" aria-hidden />}
      <span className="min-w-0 flex-1 truncate">{entry.name}<small className="ml-2 text-micro text-muted-foreground">from {parentKey(entry.original_path).split("/").slice(-2).join("/")} · {formatWhen(entry.deleted_at)}</small></span>
      {entry.actions.includes("restore") && <button type="button" onClick={() => void restore(entry)} className="inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs hover:bg-background"><RotateCcw className="size-3" aria-hidden />Restore</button>}
      {entry.actions.includes("purge") && <button type="button" onClick={() => void purge(entry)} className="inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs text-destructive hover:bg-background"><Trash2 className="size-3" aria-hidden />Delete forever</button>}
    </li>)}
  </ul>
}

function OpDialog({ dialog, close, workspaceId, crewId, folder, places, names, done, fail }: {
  dialog: NonNullable<Dialog>
  close: () => void
  workspaceId: string
  crewId: string
  folder: string
  places: Place[]
  names: Set<string>
  done: (text: string) => void
  fail: (error: unknown, prefix?: string) => void
}) {
  const [value, setValue] = useState(dialog.kind === "rename" ? dialog.item.name : "")
  const [target, setTarget] = useState(places.find(p => p.id === "shared")?.root ?? folder)
  const [sub, setSub] = useState("")
  const [busy, setBusy] = useState(false)
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => { input.current?.focus(); input.current?.select() }, [])
  const run = async (fn: () => Promise<string>) => {
    setBusy(true)
    try { done(await fn()) } catch (error) { fail(error) } finally { setBusy(false) }
  }
  if (dialog.kind === "share") return <ShareDialog item={dialog.item} workspaceId={workspaceId} crewId={crewId} close={close} fail={fail} />
  const title = dialog.kind === "new-folder" ? "New folder" : dialog.kind === "rename" ? `Rename ${dialog.item.name}` : `Move ${dialog.item.name}`
  const submit = () => {
    if (dialog.kind === "new-folder") {
      const name = value.trim()
      if (!name || name.includes("/")) return
      if (names.has(name)) { fail(new Error("Something with this name is already here.")); return }
      void run(async () => { await makeFolder({ workspaceId, crewId, folderKey: `${folder}/${name}` }); return `${name} is created.` })
    } else if (dialog.kind === "rename") {
      const name = value.trim()
      if (!name || name.includes("/") || name === dialog.item.name) return
      void run(async () => { await moveItem({ workspaceId, crewId, from: dialog.item.path, to: `${parentKey(dialog.item.path)}/${name}`, etag: dialog.item.etag }); return `${dialog.item.name} is renamed to ${name}.` })
    } else {
      const dest = [target, sub.trim().replace(/^\/+|\/+$/g, "")].filter(Boolean).join("/")
      void run(async () => { await moveItem({ workspaceId, crewId, from: dialog.item.path, to: `${dest}/${dialog.item.name}`, etag: dialog.item.etag }); return `${dialog.item.name} is moved to ${places.find(p => p.root === target)?.label ?? dest}${sub ? `/${sub}` : ""}.` })
    }
  }
  return <form role="dialog" aria-label={title} onSubmit={e => { e.preventDefault(); submit() }} onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); close() } }}
    className="space-y-2 rounded-md border bg-background p-3 shadow-sm" data-testid="crew-files-dialog">
    <p className="font-medium">{title}</p>
    {dialog.kind === "move"
      ? <>
        <label className="block text-xs">Place
          <select value={target} onChange={e => setTarget(e.target.value)} className="mt-0.5 block min-h-8 w-full rounded-md border bg-background px-2">
            {places.filter(p => p.root && !p.runtimeOnly && p.id !== "chat").map(p => <option key={p.id} value={p.root}>{p.label}</option>)}
          </select></label>
        <label className="block text-xs">Folder inside it (optional)
          <input ref={input} value={sub} onChange={e => setSub(e.target.value)} placeholder="reports/2026" className="mt-0.5 block min-h-8 w-full rounded-md border bg-background px-2" /></label>
        <p className="text-xs text-muted-foreground">Who sees it there: {places.find(p => p.root === target)?.audience}</p>
      </>
      : <input ref={input} value={value} onChange={e => setValue(e.target.value)} aria-label="Name" className="block min-h-8 w-full rounded-md border bg-background px-2" />}
    <div className="flex gap-1.5">
      <button type="submit" disabled={busy} className="rounded-md bg-primary px-2.5 py-1 text-xs text-primary-foreground">{busy ? "Working…" : dialog.kind === "new-folder" ? "Create" : dialog.kind === "rename" ? "Rename" : "Move"}</button>
      <button type="button" onClick={close} className="rounded-md border px-2.5 py-1 text-xs">Cancel</button>
    </div>
  </form>
}

function ShareDialog({ item, workspaceId, crewId, close, fail }: {
  item: CrewFileItem
  workspaceId: string
  crewId: string
  close: () => void
  fail: (error: unknown, prefix?: string) => void
}) {
  const [grants, setGrants] = useState<FileGrant[] | null>(null)
  const [members, setMembers] = useState<{ id: string; name: string }[]>([])
  const [user, setUser] = useState("")
  const [level, setLevel] = useState<FileGrant["level"]>("viewer")
  const [note, setNote] = useState("")
  const [n, setN] = useState(0)
  useEffect(() => {
    listGrants({ workspaceId, crewId, key: item.path }).then(setGrants).catch(e => { fail(e); setGrants([]) })
  }, [workspaceId, crewId, item.path, n, fail])
  useEffect(() => {
    apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/members?workspace_id=${encodeURIComponent(workspaceId)}`)
      .then(r => r.ok ? r.json() : [])
      .then((rows: unknown) => {
        const list = Array.isArray(rows) ? rows : Array.isArray((rows as { members?: unknown })?.members) ? (rows as { members: unknown[] }).members : []
        setMembers(list.map(raw => {
          const m = raw as Record<string, unknown>
          const id = String(m.user_id ?? m.userId ?? m.id ?? "")
          return { id, name: String(m.full_name ?? m.name ?? m.email ?? id) }
        }).filter(m => m.id))
      }).catch(() => setMembers([]))
  }, [workspaceId])
  const add = async () => {
    if (!user) return
    try {
      const res = await createGrant({ workspaceId, crewId, key: item.path, userId: user, level })
      setNote(res.effective_level !== level ? `Their workspace role limits this to ${res.effective_level}.` : "")
      setN(x => x + 1)
    } catch (e) { fail(e) }
  }
  return <div role="dialog" aria-label={`Share ${item.name}`} className="space-y-2 rounded-md border bg-background p-3 shadow-sm" data-testid="crew-files-share"
    onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); close() } }}>
    <p className="font-medium">Share {item.name}</p>
    <p className="text-xs text-muted-foreground">People outside the crew see only this {item.is_dir ? "folder and what is in it" : "file"}, never the folders around it.</p>
    {grants === null ? <Spinner className="size-3" /> : <ul className="space-y-0.5 text-xs">
      {grants.map(g => <li key={g.id} className="flex items-center gap-2"><span className="flex-1">{g.name || g.email || g.user_id} · {g.level}{g.path !== item.path ? " (on a folder above)" : ""}</span>
        <button type="button" onClick={() => void revokeGrant({ workspaceId, crewId, id: g.id }).then(() => setN(x => x + 1)).catch(fail)} className="rounded border px-1.5">Remove</button></li>)}
      {!grants.length && <li className="text-muted-foreground">Not shared with anyone outside the crew.</li>}
    </ul>}
    <div className="flex flex-wrap gap-1.5">
      <select value={user} onChange={e => setUser(e.target.value)} aria-label="Person" className="min-h-8 flex-1 rounded-md border bg-background px-2 text-xs">
        <option value="">Choose a person…</option>
        {members.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
      </select>
      <select value={level} onChange={e => setLevel(e.target.value as FileGrant["level"])} aria-label="Access" className="min-h-8 rounded-md border bg-background px-2 text-xs">
        <option value="viewer">Viewer</option><option value="editor">Editor</option><option value="manager">Manager</option>
      </select>
      <button type="button" onClick={() => void add()} disabled={!user} className="rounded-md bg-primary px-2.5 py-1 text-xs text-primary-foreground">Share</button>
      <button type="button" onClick={close} className="rounded-md border px-2.5 py-1 text-xs">Done</button>
    </div>
    {note && <p className="text-xs text-muted-foreground">{note}</p>}
  </div>
}


function placeIcon(p: Place) {
  if (p.id === "trash") return Trash2
  if (p.id === "shared") return Users
  if (p.id === "chat") return MessageSquare
  if (p.runtimeOnly) return Lock
  return Bot
}
