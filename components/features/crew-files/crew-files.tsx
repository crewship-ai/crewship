"use client"

import { writeClipboard } from "@/lib/clipboard"
import dynamic from "next/dynamic"
import { useCallback, useEffect, useMemo, useRef, useState, type ChangeEvent, type DragEvent, type KeyboardEvent as ReactKeyboardEvent, type MouseEvent as ReactMouseEvent, type ReactNode } from "react"
import { AlertCircle, ArrowDown, ArrowUp, Bot, Check, ChevronRight, Copy, Download, Expand, File, Folder, FolderInput, FolderOpen, FolderPlus, Link2, Lock, MessageSquare, MoreHorizontal, Pencil, Plus, RefreshCw, RotateCcw, Search, Share2, SlidersHorizontal, Trash2, Upload, Users, type LucideIcon } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { Segmented } from "@/components/ui/segmented"
import { cn } from "@/lib/utils"
import { copyToFolder } from "./copy-to-folder"
import { fileErrorMessage, FileRequestError } from "@/lib/crew-files/errors"
import { crewContentPath } from "@/lib/crew-files/paths"
import { uploadCrewFile, UploadConflict, type UploadOutcome, type UploadResult } from "@/lib/crew-files/upload"
import {
  createGrant, fileActivity, keepBothName, listFolder, listGrants, listTrash, makeFolder, moveItem,
  parentKey, purgeItem, restoreItem, revokeGrant, trashItem,
  type CrewFileItem, type FileAction, type FileEvent, type FileGrant, type TrashEntry,
} from "@/lib/crew-files/api"
import { apiFetch } from "@/lib/api-fetch"

import { FileWorkspace } from "@/components/features/chat/files/file-workspace"
import { leaveFileEdits } from "@/components/features/chat/files/file-edits"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"

import { fileKindIcon } from "./file-kind"
import { PlaceFace } from "./place-face"
import { buildPlaces, crumbs, isRunPlatformFile, placeOf, type CrewFilesPeople, type Place, type PlaceId } from "./places"
import { stagedNote, uploadStatus } from "./status"

/** A file handed to the chat composer or the chat's preview pane. */
export interface CrewFileRef {
  path: string
  name: string
  size: number
  crewId: string
  /** The server lets this person change the file. */
  canEdit?: boolean
  /** Where it is, in words, for the header of the opened file. */
  where?: string
}

export interface CrewFilesProps {
  workspaceId: string
  /** The crew's icon and its agents' avatars and names, as the rest of the app shows them. */
  people?: CrewFilesPeople | null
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
  /** Show this one place and no place picker (the chat panel's Run records and Trash). */
  lockPlace?: PlaceId
  /** The opened file has unsaved text; whoever takes this explorer away asks first. */
  onDirtyChange?: (dirty: boolean) => void
}

type Status = { kind: "busy" | "done" | "failed" | "hint"; text: string; action?: { label: string; run: () => void } } | null

/** A name being typed in the list itself: a new folder's, or an item's new one. */
type Editing = { kind: "new-folder"; initial: string } | { kind: "rename"; item: CrewFileItem } | null

type SortKey = "name" | "modified" | "size"

type Conflict = { file: File; folder: string; etag?: string }

export type Dialog =
  | { kind: "move"; item: CrewFileItem }
  | { kind: "share"; item: CrewFileItem }
  | null

export type MenuState = { item: CrewFileItem; x: number; y: number; opener: HTMLElement | null } | null

export const has = (item: { actions: FileAction[] } | null | undefined, a: FileAction) => !!item?.actions.includes(a)

export function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`
  return `${(bytes / 1024 / 1024 / 1024).toFixed(1)} GB`
}

export function formatWhen(iso?: string): string {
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
const OpenInGridCraft = dynamic(() => import("./open-in-craft"))

/** "untitled folder", or "untitled folder 2" when that name is taken. */
export function freeFolderName(taken: ReadonlySet<string>): string {
  const base = "untitled folder"
  if (!taken.has(base)) return base
  for (let n = 2; n < 1000; n++) if (!taken.has(`${base} ${n}`)) return `${base} ${n}`
  return `${base} ${Date.now()}`
}

/** Why a name can't be used in this folder, or null when it can. */
function nameProblem(name: string, taken: ReadonlySet<string>): string | null {
  if (!name) return "Type a name."
  if (name.includes("/")) return "A name can’t contain a slash."
  if (name === "." || name === "..") return "This name is reserved."
  if (taken.has(name)) return `“${name}” is already in this folder. Choose another name.`
  return null
}

/**
 * The crew file explorer (D4): one component for the chat side panel
 * (narrow) and the Crews dock (wide). Places on the left say
 * where a file lives and who sees it; the server's per-item actions decide
 * every button, menu entry and drop.
 */
export function CrewFiles(props: CrewFilesProps) {
  const { workspaceId, crewId, layout } = props
  const narrow = layout === "narrow"
  const [agents, setAgents] = useState<string[]>([])
  const places = useMemo(() => buildPlaces({ crewId, crewName: props.crewName, agentSlug: props.agentSlug, agentName: props.agentName, chatId: props.chatId, agents, people: props.people }),
    [crewId, props.crewName, props.agentSlug, props.agentName, props.chatId, agents, props.people])
  const [placeId, setPlaceId] = useState<PlaceId>(props.lockPlace ?? props.initialPlace ?? (props.agentSlug ? "home" : "shared"))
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
  const [editing, setEditing] = useState<Editing>(null)
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: "name", desc: false })
  const [areaMenu, setAreaMenu] = useState<{ x: number; y: number } | null>(null)
  const focusAfterList = useRef<string | null>(null)
  const rowRefs = useRef(new Map<string, HTMLButtonElement>())
  const returnFocus = useRef<string | null>(null)
  const picker = useRef<HTMLInputElement>(null)
  const generation = useRef(0)
  const refresh = useCallback(() => setNonce(n => n + 1), [])
  const { onDirtyChange } = props
  const [fileDirty, setFileDirty] = useState(false)
  const reportDirty = useCallback((dirty: boolean) => { setFileDirty(dirty); onDirtyChange?.(dirty) }, [onDirtyChange])
  // Everything that changes the selection goes through here.
  const leaveFile = useCallback((go: () => void) => leaveFileEdits(fileDirty, () => { if (fileDirty) reportDirty(false); go() }), [fileDirty, reportDirty])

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
    leaveFile(() => {
      setPlaceId(id)
      setFolder(next.root)
      setSelected(null)
      setQuery("")
      setSearchHits(null)
      setMenu(null)
      setEditing(null)
    })
  }, [places, leaveFile])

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
    // Run records leave out the instruction files the platform writes into every run, as dotfiles are left out.
    const runsRoot = places.find(p => p.id === "runs")?.root
    const list = (searchHits ?? items ?? []).filter(i => showHidden || (!i.name.startsWith(".") && !isRunPlatformFile(runsRoot, i.path)))
    const byName = (a: CrewFileItem, b: CrewFileItem) => a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" })
    const when = (i: CrewFileItem) => Date.parse(i.mod_time ?? "") || 0
    const compare = sort.key === "size" ? (a: CrewFileItem, b: CrewFileItem) => a.size - b.size
      : sort.key === "modified" ? (a: CrewFileItem, b: CrewFileItem) => when(a) - when(b) : byName
    // Folders stay first whatever the column, as in a desktop file manager.
    return [...list].sort((a, b) => a.is_dir !== b.is_dir ? (a.is_dir ? -1 : 1) : (sort.desc ? -1 : 1) * compare(a, b) || byName(a, b))
  }, [items, searchHits, showHidden, sort, places])

  // A list that loads again, or a search that leaves the file out, does not
  // close it: the editor beside the list would lose its text.
  const listed = rows.find(r => r.path === selected) ?? null
  const [lastListed, setLastListed] = useState<CrewFileItem | null>(null)
  if (listed && listed !== lastListed) setLastListed(listed)
  const selectedItem = listed ?? (selected && lastListed?.path === selected && (items === null || fileDirty) ? lastListed : null)
  const canWriteHere = !writeRefused && !place.runtimeOnly && place.id !== "trash" && (folderActions ? folderActions.includes("write") : rows.some(r => has(r, "write")))
  const readOnly = place.id !== "trash" && !canWriteHere

  // Keep keyboard focus on the row it was on after a list change.
  useEffect(() => {
    if (focusIndex >= rows.length && rows.length) setFocusIndex(rows.length - 1)
  }, [rows.length, focusIndex])

  // A folder just created or an item just renamed takes the keyboard focus once it is listed.
  useEffect(() => {
    const key = focusAfterList.current
    if (!key) return
    const index = rows.findIndex(r => r.path === key)
    if (index < 0) return
    focusAfterList.current = null
    setFocusIndex(index)
    requestAnimationFrame(() => rowRefs.current.get(key)?.focus())
  }, [rows])

  const focusRow = (index: number) => {
    const row = rows[index]
    if (!row) return
    setFocusIndex(index)
    rowRefs.current.get(row.path)?.focus()
  }

  const openItem = (item: CrewFileItem, opener?: HTMLButtonElement | null) => {
    if (item.path === selected) return showItem(item, opener)
    leaveFile(() => showItem(item, opener))
  }
  const showItem = (item: CrewFileItem, opener?: HTMLButtonElement | null) => {
    if (item.is_dir) {
      const target = placeOf(places, item.path)
      if (target && target.id !== place.id) setPlaceId(target.id)
      setFolder(item.path)
      setSelected(null)
      setQuery("")
      setFocusIndex(0)
      setEditing(null)
      return
    }
    returnFocus.current = item.path
    setSelected(item.path)
    if (narrow && props.onPreviewFile && opener) props.onPreviewFile(fileRef(item), opener)
  }

  const fileRef = (item: CrewFileItem): CrewFileRef => ({ path: crewContentPath(crewId, item.path) ?? item.path, name: item.name, size: item.size, crewId })

  /** Moving, renaming or trashing the open file closes its editor. */
  const changing = (item: CrewFileItem, go: () => void) => {
    if (item.path !== selected || !fileDirty) { go(); return }
    leaveFile(() => { setSelected(null); go() })
  }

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
      const removed = await trashItem({ workspaceId, crewId, key: item.path })
      const undo = async () => {
        try {
          await restoreItem({ workspaceId, crewId, id: removed.id })
          focusAfterList.current = item.path
          say(`${item.name} is back where it was.`)
          refresh()
        } catch (error) { fail(error, `${item.name} wasn’t restored: `) }
      }
      setStatus({ kind: "done", text: `${item.name} is in the trash.`, action: removed?.id ? { label: "Undo", run: () => void undo() } : undefined })
      if (selected === item.path) setSelected(null)
      refresh()
    } catch (error) { fail(error, `${item.name} wasn’t moved to the trash: `) }
  }

  // ── Names typed in the list: a new folder, a rename ──────────────────────
  const startNewFolder = () => {
    setQuery("")
    setMenu(null)
    setEditing({ kind: "new-folder", initial: freeFolderName(new Set((items ?? []).map(i => i.name))) })
  }
  const startRename = (item: CrewFileItem) => { setMenu(null); setEditing({ kind: "rename", item }) }
  const stopEditing = () => {
    const back = editing?.kind === "rename" ? editing.item.path : null
    setEditing(null)
    if (back) requestAnimationFrame(() => rowRefs.current.get(back)?.focus())
  }
  const createFolder = async (name: string) => {
    await makeFolder({ workspaceId, crewId, folderKey: `${folder}/${name}` })
    focusAfterList.current = `${folder}/${name}`
    setEditing(null)
    say(`${name} is created.`)
    refresh()
  }
  const renameTo = async (item: CrewFileItem, name: string) => {
    const to = `${parentKey(item.path)}/${name}`
    await moveItem({ workspaceId, crewId, from: item.path, to, etag: item.etag })
    focusAfterList.current = to
    setEditing(null)
    if (selected === item.path) setSelected(null)
    say(`${item.name} is renamed to ${name}.`)
    refresh()
  }

  const copyTo = async (item: CrewFileItem, folderKey: string, label: string) => {
    const result = await copyToFolder({ workspaceId, crewId, item, folderKey, label })
    if (result.kind === "failed") return setStatus(result)
    say(result.text + (place.id === "chat" ? " The original stays in this chat." : ""))
    refresh()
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
    const staged: File[] = []
    const notReplaced: Conflict[] = []
    let failed = false
    for (const c of batch) {
      // Replace needs the version that was seen; a name held by a folder has none.
      if (choice === "replace" && !c.etag) { notReplaced.push(c); continue }
      try {
        let result: UploadResult
        if (choice === "replace") result = await uploadCrewFile({ workspaceId, crewId, folderKey: c.folder, file: c.file, onConflict: "replace", etag: c.etag })
        else {
          const name = keepBothName(c.file.name, taken)
          taken.add(name)
          result = await uploadCrewFile({ workspaceId, crewId, folderKey: c.folder, file: c.file, name, onConflict: "ask" })
        }
        if (result === "staged") staged.push(c.file)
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
    } else if (done.length && !failed) say((choice === "replace" ? `Replaced ${done.join(", ")}.` : `Kept both: ${done.join(", ")} saved under a new name.`) + stagedNote(staged, done.length, props.agentName || "the agent"))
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
        if (event.altKey && folder !== place.root) { leaveFile(() => { setSelected(null); setFolder(parentKey(folder)) }); break }
        focusRow(Math.max(0, focusIndex - 1)); break
      case "Home": event.preventDefault(); focusRow(0); break
      case "End": event.preventDefault(); focusRow(rows.length - 1); break
      case "Enter": if (row) { event.preventDefault(); openItem(row, rowRefs.current.get(row.path)) } break
      case "F2": if (row && has(row, "organize")) { event.preventDefault(); changing(row, () => startRename(row)) } break
      case "Delete": if (row && has(row, "organize")) { event.preventDefault(); changing(row, () => void trashOne(row)) } break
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
  // Nothing when no change is recorded (a file the agent made inside its
  // container): an empty cell reads better than "unknown" on every row.
  const by = (item: CrewFileItem) => {
    const ev = lastBy.get(item.path)
    if (!ev) return ""
    return ev.actor_kind === "agent" ? ev.actor || "agent" : ev.actor_name || "a person"
  }
  const lastChange = (item: CrewFileItem) => {
    const ev = lastBy.get(item.path)
    return ev ? `${by(item)} · ${formatWhen(ev.at)}` : null
  }
  const isNew = (item: CrewFileItem) => {
    const ev = lastBy.get(item.path)
    return !!ev && ev.actor_kind === "agent" && Date.now() - Date.parse(ev.at) < 86_400_000
  }

  // With a file open beside the list, the list keeps the name and size only.
  const compact = !narrow && !!selectedItem && !selectedItem.is_dir
  const columns = compact ? "grid-cols-[1fr_4.5rem]" : "grid-cols-[1fr_7rem_7rem_5rem]"
  const takenNames = useMemo(() => new Set((items ?? []).map(i => i.name)), [items])
  const sortHeader = (key: SortKey, label: string, right = false) => {
    const on = sort.key === key
    return <span role="columnheader" aria-sort={on ? (sort.desc ? "descending" : "ascending") : "none"} className={cn(right && "text-right")}>
      <button type="button" onClick={() => setSort(s => ({ key, desc: s.key === key ? !s.desc : key !== "name" }))} title={`Sort by ${label.toLowerCase()}`}
        className={cn("inline-flex items-center gap-0.5 uppercase hover:text-foreground", on && "text-foreground")}>
        {label}{on && (sort.desc ? <ArrowDown className="size-2.5" aria-hidden /> : <ArrowUp className="size-2.5" aria-hidden />)}</button>
    </span>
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
              <PlaceFace place={p} />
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
          <button type="button" onClick={startNewFolder} aria-label="New folder" title="New folder"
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
          : <button type="button" onClick={() => leaveFile(() => { setSelected(null); setFolder(c.key) })} className="hover:underline">{c.label}</button>}
      </span>)}
    </nav>
  )

  const list = place.id === "trash"
    ? <TrashList entries={trash} error={listError} workspaceId={workspaceId} crewId={crewId} onChanged={refresh} say={say} fail={fail} />
    : listError ? <div role="alert" className="space-y-2 p-3 text-sm"><p className="flex items-start gap-1.5 text-destructive"><AlertCircle className="mt-0.5 size-3.5" aria-hidden />This folder couldn’t be listed: {listError}</p>
      <button type="button" onClick={refresh} className="rounded-md border px-2 py-1 text-xs hover:bg-accent">Try again</button></div>
    : items === null ? <p role="status" className="flex items-center gap-2 p-3 text-xs text-muted-foreground"><Spinner className="size-3" />Loading…</p>
    : rows.length === 0 && editing?.kind !== "new-folder" ? <p className="p-3 text-sm text-muted-foreground">{query ? `Nothing matches “${query}”${searchAll ? " in any place" : ` in ${place.label}`}.` : "This folder is empty."}{!query && canWriteHere ? " Drop files here or use Upload." : ""}</p>
    : <div role="grid" aria-label={`${place.label} files`} aria-rowcount={rows.length} onKeyDown={onListKey} data-testid="crew-files-list">
      {!narrow && <div role="row" className={cn("grid gap-2 border-b px-2 py-1 text-micro uppercase text-muted-foreground", columns)}>
        {sortHeader("name", "Name")}{!compact && <>{sortHeader("modified", "Modified")}<span role="columnheader">By</span></>}{sortHeader("size", "Size", true)}</div>}
      {editing?.kind === "new-folder" && <div role="row" data-testid="crew-files-new-folder" className="flex items-start gap-2 rounded-md bg-accent px-2 py-1">
        <Folder className="mt-1.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
        <NameEditor mode="create" label="Folder name" initial={editing.initial} taken={takenNames} onCommit={createFolder} onCancel={stopEditing} />
      </div>}
      {rows.map((item, index) => {
        const Icon = item.is_dir ? Folder : fileKindIcon(item.name)
        if (editing?.kind === "rename" && editing.item.path === item.path) return <div role="row" key={item.path} data-path={item.path} className="flex items-start gap-2 rounded-md bg-accent px-2 py-1">
          <Icon className="mt-1.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
          <NameEditor mode="rename" label={`New name for ${item.name}`} initial={item.name} taken={takenNames} onCommit={name => renameTo(item, name)} onCancel={stopEditing} />
        </div>
        return <div role="row" key={item.path} aria-selected={selected === item.path} data-path={item.path}
          onDragOver={e => onDragOver(e, item.is_dir ? item : null)} onDrop={e => onDrop(e, item.is_dir ? item : null)}
          onContextMenu={e => openMenu(e, item)}
          className={cn("group flex items-center rounded-md hover:bg-accent", selected === item.path && "bg-accent", dropOn === item.path && "ring-1 ring-primary/50 bg-primary/10")}>
          <button type="button" role="gridcell" tabIndex={index === focusIndex ? 0 : -1}
            ref={el => { if (el) rowRefs.current.set(item.path, el); else rowRefs.current.delete(item.path) }}
            onClick={e => { setFocusIndex(index); openItem(item, e.currentTarget) }} onFocus={() => setFocusIndex(index)}
            className={cn("min-w-0 flex-1 items-center gap-2 px-2 py-1.5 text-left text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring",
              narrow ? "flex" : cn("grid", columns))}>
            <span className="flex min-w-0 items-center gap-2">
              <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="truncate">{item.name}</span>
              {isNew(item) && <small className="rounded bg-primary/10 px-1 text-micro text-primary">New</small>}
              {item.pending && <small data-testid="crew-files-pending" title="Saved. The crew is idle, so the agent sees this file when the crew next starts." className="rounded bg-muted px-1 text-micro text-muted-foreground">Waiting for agent</small>}
              {searchHits && <small className="truncate text-micro text-muted-foreground">{placeOf(places, item.path)?.label}</small>}
            </span>
            {narrow && !item.is_dir && <span className="ml-auto shrink-0 pl-2 text-micro tabular-nums text-muted-foreground">{formatSize(item.size)}</span>}
            {!narrow && <>{!compact && <><span className="text-xs text-muted-foreground">{formatWhen(item.mod_time)}</span>
              <span className="truncate text-xs text-muted-foreground">{by(item)}</span></>}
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
      : status ? <p className="flex items-start gap-1.5">{status.kind === "done" ? <Check className="mt-0.5 size-3 text-success" aria-hidden /> : status.kind === "failed" ? <AlertCircle className="mt-0.5 size-3" aria-hidden /> : <Upload className="mt-0.5 size-3" aria-hidden />}<span>{status.text}</span>
        {status.action && <button type="button" onClick={status.action.run} data-testid="crew-files-status-action" className="ml-1 rounded border px-1.5 text-foreground hover:bg-accent">{status.action.label}</button>}</p>
      : place.id !== "trash" && readOnly && <p>{place.runtimeOnly ? "Run records are written by the runtime only. Copy a file to an agent’s files to work on it." : "Read-only: you can open and download files here, not change them."}</p>}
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

  const detail = selectedItem && !selectedItem.is_dir && (!narrow || !props.onPreviewFile) && <aside aria-label={selectedItem.name} data-testid="crew-files-detail"
    className={cn("flex min-h-0 flex-col", narrow ? "absolute inset-0 z-10 bg-background" : "w-1/2 min-w-[22rem] max-w-[60rem] shrink-0 border-l")}
    onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); leaveFile(closeDetail) } }}>
    <FilePane item={selectedItem} props={props} place={placeOf(places, selectedItem.path) ?? place} lastChange={lastChange(selectedItem)} onClose={closeDetail} fail={fail}
      onShare={() => setDialog({ kind: "share", item: selectedItem })} onSaved={refresh} onDirty={reportDirty}
      onMore={opener => { const r = opener.getBoundingClientRect(); setMenu({ item: selectedItem, x: r.left, y: r.bottom, opener }) }} />
  </aside>

  return <div className={cn("relative flex h-full min-h-0 text-sm", narrow ? "flex-col gap-2 p-2" : "flex-row")}
    data-testid="crew-files" data-layout={layout}
    onDragOver={e => onDragOver(e, null)} onDragLeave={() => setDropOn(null)} onDrop={e => onDrop(e, null)}
    onClick={() => { if (menu) setMenu(null); if (areaMenu) setAreaMenu(null); if (viewMenu) setViewMenu(false) }}>
    {!props.lockPlace && placeList}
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
        done={(text) => { say(text); setDialog(null); refresh() }} fail={fail} />}
      <div className="relative min-h-0 flex-1 overflow-auto" data-testid="crew-files-area"
        onContextMenu={e => {
          // Right-click on the empty part of the folder: what can be done to the folder itself.
          if (place.id === "trash" || (e.target as HTMLElement).closest("[role=row]")) return
          e.preventDefault()
          setMenu(null)
          setAreaMenu({ x: e.clientX, y: e.clientY })
        }}>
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
        rename: () => changing(menu.item, () => startRename(menu.item)),
        move: () => changing(menu.item, () => setDialog({ kind: "move", item: menu.item })),
        duplicate: () => duplicate(menu.item),
        copyPath: () => { void writeClipboard(crewContentPath(crewId, menu.item.path) ?? menu.item.path).then(() => say("Path copied."), () => say("Couldn’t copy the path.", "failed")) },
        share: () => setDialog({ kind: "share", item: menu.item }),
        trash: () => changing(menu.item, () => void trashOne(menu.item)),
        copyHome: props.agentSlug ? () => void copyTo(menu.item, `${crewId}/${props.agentSlug}`, `${props.agentName || props.agentSlug}’s home`) : undefined,
        copyShared: () => void copyTo(menu.item, `crews/${crewId}/shared`, `Crew shared · ${props.crewName || "this crew"}`),
      }} />}
    {areaMenu && <MenuShell label={`${place.label} actions`} x={areaMenu.x} y={areaMenu.y} close={() => setAreaMenu(null)} testId="crew-files-area-menu">
      {canWriteHere && <MenuButton icon={FolderPlus} label="New folder" run={() => { setAreaMenu(null); startNewFolder() }} />}
      {canWriteHere && <MenuButton icon={Upload} label="Upload files" run={() => { setAreaMenu(null); picker.current?.click() }} />}
      <MenuButton icon={RefreshCw} label="Refresh" run={() => { setAreaMenu(null); refresh() }} separated={canWriteHere} />
      <MenuButton icon={showHidden ? Check : File} label={showHidden ? "Hide hidden files" : "Show hidden files"} run={() => { setAreaMenu(null); setShowHidden(v => !v) }} />
    </MenuShell>}
  </div>
}

const menuItemClass = "flex w-full items-center gap-2 rounded px-2 py-1.5 text-left outline-none hover:bg-accent focus-visible:bg-accent"

/** A menu at a point on the screen: arrows move, Escape closes, focus starts on the first entry. */
export function MenuShell({ label, x, y, close, testId, children }: { label: string; x: number; y: number; close: () => void; testId: string; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => { ref.current?.querySelector<HTMLElement>("[role=menuitem]")?.focus() }, [])
  const onKey = (e: ReactKeyboardEvent) => {
    const buttons = [...(ref.current?.querySelectorAll<HTMLElement>("[role=menuitem]") ?? [])]
    const i = buttons.indexOf(document.activeElement as HTMLElement)
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); close() }
    if (e.key === "ArrowDown") { e.preventDefault(); buttons[(i + 1) % buttons.length]?.focus() }
    if (e.key === "ArrowUp") { e.preventDefault(); buttons[(i - 1 + buttons.length) % buttons.length]?.focus() }
  }
  const width = typeof window === "undefined" ? 9999 : window.innerWidth
  const height = typeof window === "undefined" ? 9999 : window.innerHeight
  return <div ref={ref} role="menu" aria-label={label} onKeyDown={onKey} onClick={e => e.stopPropagation()} data-testid={testId}
    style={{ position: "fixed", left: Math.max(4, Math.min(x, width - 220)), top: Math.max(4, Math.min(y, height - 340)) }}
    className="z-50 min-w-[12rem] rounded-md border bg-popover p-1 text-sm shadow-md">{children}</div>
}

export function MenuButton({ icon: Icon, label, run, separated, danger }: { icon: LucideIcon; label: string; run: () => void; separated?: boolean; danger?: boolean }) {
  return <>
    {separated && <div role="separator" className="my-1 border-t" />}
    <button type="button" role="menuitem" onClick={run} className={cn(menuItemClass, danger && "text-destructive")}>
      <Icon className="size-3.5 shrink-0" aria-hidden />{label}</button>
  </>
}

/**
 * The name field in a list row. Enter saves, Escape cancels, and clicking
 * away saves a usable name, as in a desktop file manager. A name that can't
 * be used says why under the field and keeps the field open.
 */
export function NameEditor({ mode, label, initial, taken, onCommit, onCancel }: {
  mode: "create" | "rename"
  label: string
  initial: string
  taken: ReadonlySet<string>
  onCommit: (name: string) => Promise<void>
  onCancel: () => void
}) {
  const [value, setValue] = useState(initial)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const input = useRef<HTMLInputElement>(null)
  const settled = useRef(false)
  useEffect(() => {
    const el = input.current
    if (!el) return
    el.focus()
    // A file keeps its extension unless the person selects it too.
    const dot = initial.lastIndexOf(".")
    el.setSelectionRange(0, mode === "rename" && dot > 0 ? dot : initial.length)
  }, [initial, mode])
  const others = useMemo(() => { const set = new Set(taken); if (mode === "rename") set.delete(initial); return set }, [taken, initial, mode])
  const cancel = () => { if (settled.current) return; settled.current = true; onCancel() }
  const commit = async () => {
    if (settled.current || busy) return
    const name = value.trim()
    if (mode === "rename" && name === initial) { cancel(); return }
    const problem = nameProblem(name, others)
    if (problem) { setError(problem); return }
    setBusy(true)
    try {
      await onCommit(name)
      settled.current = true
    } catch (e) {
      setBusy(false)
      setError(fileErrorMessage(e))
      requestAnimationFrame(() => input.current?.focus())
    }
  }
  return <span className="flex min-w-0 flex-1 flex-col gap-0.5">
    <input ref={input} value={value} disabled={busy} aria-label={label} aria-invalid={!!error} data-testid="crew-files-name-input"
      onChange={e => { setValue(e.target.value); setError(null) }}
      onClick={e => e.stopPropagation()}
      onKeyDown={e => {
        // The list's own keys (Delete, arrows, F2) must not act while a name is typed.
        e.stopPropagation()
        if (e.key === "Enter") { e.preventDefault(); void commit() }
        if (e.key === "Escape") { e.preventDefault(); cancel() }
      }}
      onBlur={() => {
        if (settled.current || busy) return
        const name = value.trim()
        if (error || nameProblem(name, others) || (mode === "rename" && name === initial)) cancel()
        else void commit()
      }}
      className="h-7 w-full min-w-0 rounded border border-ring bg-background px-1.5 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring" />
    {error ? <small role="alert" className="text-micro text-destructive">{error}</small>
      : <small className="text-micro text-muted-foreground">{busy ? "Saving…" : "Enter to save · Esc to cancel"}</small>}
  </span>
}

export function ContextMenu({ menu, place, props, close, actions }: {
  menu: NonNullable<MenuState>
  place: Place
  props: CrewFilesProps
  close: () => void
  actions: Record<"open" | "rename" | "move" | "duplicate" | "copyPath" | "share" | "trash" | "copyShared", () => void> & { addToChat?: () => void; copyHome?: () => void; newFolder?: () => void; uploadHere?: () => void }
}) {
  const item = menu.item
  // Three groups: use it, organise it, remove it.
  const entries: { label: string; icon: LucideIcon; run?: () => void; show: boolean; group: number; danger?: boolean }[] = [
    { label: "Open", icon: FolderOpen, run: actions.open, show: has(item, "read"), group: 0 },
    { label: "Add to chat", icon: Plus, run: actions.addToChat, show: !item.is_dir && has(item, "read") && !!actions.addToChat, group: 0 },
    { label: "Download", icon: Download, show: !item.is_dir && has(item, "read"), group: 0 },
    { label: place.id === "runs" ? `Copy to ${props.agentName || props.agentSlug}’s home` : "", icon: Copy, run: actions.copyHome, show: place.id === "runs" && !!actions.copyHome && has(item, "read"), group: 1 },
    { label: "Copy to Crew shared", icon: Copy, run: actions.copyShared, show: place.id === "chat" && has(item, "read"), group: 1 },
    { label: "New folder inside", icon: FolderPlus, run: actions.newFolder, show: item.is_dir && has(item, "write") && !!actions.newFolder, group: 1 },
    { label: "Upload here…", icon: Upload, run: actions.uploadHere, show: item.is_dir && has(item, "write") && !!actions.uploadHere, group: 1 },
    { label: "Rename", icon: Pencil, run: actions.rename, show: has(item, "organize"), group: 1 },
    { label: "Move to…", icon: FolderInput, run: actions.move, show: has(item, "organize"), group: 1 },
    { label: "Duplicate", icon: Copy, run: actions.duplicate, show: has(item, "read") && place.id !== "runs" && place.id !== "chat", group: 1 },
    { label: "Copy path", icon: Link2, run: actions.copyPath, show: true, group: 1 },
    { label: "Share…", icon: Share2, run: actions.share, show: has(item, "share"), group: 1 },
    { label: "Move to Trash", icon: Trash2, run: actions.trash, show: has(item, "organize"), group: 2, danger: true },
  ]
  const download = `/api/v1/crews/${encodeURIComponent(props.crewId)}/files/download?workspace_id=${encodeURIComponent(props.workspaceId)}&path=${encodeURIComponent(crewContentPath(props.crewId, item.path) ?? item.path)}`
  const shown = entries.filter(e => e.show)
  return <MenuShell label={`${item.name} actions`} x={menu.x} y={menu.y} close={close} testId="crew-files-menu">
    {shown.map((e, i) => {
      const separated = i > 0 && shown[i - 1].group !== e.group
      return e.label === "Download"
        ? <AuthenticatedDownload key="download" role="menuitem" href={download} download={item.name} onClick={() => close()} className={menuItemClass}>
          <Download className="size-3.5 shrink-0" aria-hidden />Download</AuthenticatedDownload>
        : <MenuButton key={e.label} icon={e.icon} label={e.label} run={() => { close(); e.run?.() }} separated={separated} danger={e.danger} />
    })}
  </MenuShell>
}

/**
 * The opened file, beside the list: the file itself (preview, or the editor
 * for text the person may change) under one line that says where it is, who
 * sees it and who changed it last. Everything else is in the row's menu.
 */
function FilePane({ item, props, place, lastChange, onClose, fail, onShare, onMore, onSaved, onDirty }: {
  item: CrewFileItem
  props: CrewFilesProps
  place: Place
  lastChange: string | null
  onClose: () => void
  fail: (error: unknown, prefix?: string) => void
  onShare: () => void
  onMore: (opener: HTMLElement) => void
  onSaved: () => void
  onDirty: (dirty: boolean) => void
}) {
  const { workspaceId, crewId } = props
  // The editor reports "no changes" when it opens; only a change that was
  // there and is gone (saved) refreshes the list.
  const wasDirty = useRef(false)
  const [dirty, setDirty] = useState(false)
  // A newer version opens anew, but never over text that is not saved.
  const version = `${item.path}:${item.etag ?? item.mod_time ?? ""}`
  const [opened, setOpened] = useState({ path: item.path, version })
  if (opened.version !== version && (!dirty || opened.path !== item.path)) setOpened({ path: item.path, version })
  const content = crewContentPath(crewId, item.path) ?? item.path
  const download = `/api/v1/crews/${encodeURIComponent(crewId)}/files/download?workspace_id=${encodeURIComponent(workspaceId)}&path=${encodeURIComponent(content)}`
  const button = "inline-flex h-8 items-center gap-1 rounded-md border px-2 text-xs hover:bg-accent"
  const subtitle = [place.label, `visible to ${place.who}`, formatSize(item.size), lastChange ?? (item.mod_time ? `changed ${formatWhen(item.mod_time)}` : null)].filter(Boolean).join(" · ")
  return <FileWorkspace key={opened.version} changedOutside={opened.version !== version} file={{ path: content, name: item.name, scope: { kind: "crew", crewId } }}
    agentId={props.agentId ?? ""} workspaceId={workspaceId} canEdit={has(item, "write")} readOnly={!has(item, "write")}
    closeLabel="Close file" onClose={onClose} subtitle={subtitle} onDirtyChange={dirty => { if (wasDirty.current && !dirty) onSaved(); wasDirty.current = dirty; setDirty(dirty); onDirty(dirty) }}
    actions={<>
      {has(item, "read") && WORKBOOK.test(item.name) && <OpenInGridCraft key={JSON.stringify([workspaceId, props.chatId, download, item.etag, item.mod_time])}
        workspaceId={workspaceId} chatId={props.chatId ?? undefined} download={download} name={item.name} className={button} fail={fail} />}
      {props.onAddToChat && <button type="button" onClick={() => { props.onAddToChat?.({ path: content, name: item.name, size: item.size, crewId }) }}
        className={button}>+ Add to chat</button>}
      {has(item, "share") && <button type="button" onClick={onShare} className={button}><Share2 className="size-3" aria-hidden />Share</button>}
      <button type="button" aria-label={`More actions for ${item.name}`} aria-haspopup="menu" onClick={e => onMore(e.currentTarget)}
        className="grid size-8 place-items-center rounded-md border text-muted-foreground hover:bg-accent"><MoreHorizontal className="size-3.5" aria-hidden /></button>
    </>} />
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

export function OpDialog({ dialog, close, workspaceId, crewId, folder, places, done, fail }: {
  dialog: NonNullable<Dialog>
  close: () => void
  workspaceId: string
  crewId: string
  folder: string
  places: Place[]
  done: (text: string) => void
  fail: (error: unknown, prefix?: string) => void
}) {
  const [target, setTarget] = useState(places.find(p => p.id === "shared")?.root ?? folder)
  const [sub, setSub] = useState("")
  const [busy, setBusy] = useState(false)
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => { input.current?.focus() }, [])
  if (dialog.kind === "share") return <ShareDialog item={dialog.item} workspaceId={workspaceId} crewId={crewId} close={close} fail={fail} />
  const title = `Move ${dialog.item.name}`
  const submit = async () => {
    const inner = sub.trim().replace(/^\/+|\/+$/g, "")
    const dest = [target, inner].filter(Boolean).join("/")
    setBusy(true)
    try {
      await moveItem({ workspaceId, crewId, from: dialog.item.path, to: `${dest}/${dialog.item.name}`, etag: dialog.item.etag })
      done(`${dialog.item.name} is moved to ${places.find(p => p.root === target)?.label ?? dest}${inner ? `/${inner}` : ""}.`)
    } catch (error) { fail(error) } finally { setBusy(false) }
  }
  return <form role="dialog" aria-label={title} onSubmit={e => { e.preventDefault(); void submit() }} onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); close() } }}
    className="space-y-2 rounded-md border bg-background p-3 shadow-sm" data-testid="crew-files-dialog">
    <p className="font-medium">{title}</p>
    <label className="block text-xs">Place
      <select value={target} onChange={e => setTarget(e.target.value)} className="mt-0.5 block min-h-8 w-full rounded-md border bg-background px-2">
        {places.filter(p => p.root && !p.runtimeOnly && p.id !== "chat").map(p => <option key={p.id} value={p.root}>{p.label}</option>)}
      </select></label>
    <label className="block text-xs">Folder inside it (optional)
      <input ref={input} value={sub} onChange={e => setSub(e.target.value)} placeholder="reports/2026" className="mt-0.5 block min-h-8 w-full rounded-md border bg-background px-2" /></label>
    <p className="text-xs text-muted-foreground">Who sees it there: {places.find(p => p.root === target)?.audience}</p>
    <div className="flex gap-1.5">
      <button type="submit" disabled={busy} className="rounded-md bg-primary px-2.5 py-1 text-xs text-primary-foreground">{busy ? "Working…" : "Move"}</button>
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
