"use client"

import { uploadLimitBytes } from "@/lib/upload-limit"
import { useCallback, useEffect, useMemo, useRef, useState, type ChangeEvent, type DragEvent, type KeyboardEvent as ReactKeyboardEvent } from "react"
import { AlertCircle, ArrowLeft, CalendarClock, Check, ChevronDown, ChevronRight, CircleDot, Download, Expand, ExternalLink, File as FileIcon, Folder, FolderOpen, FolderPlus, History, Lock, MessageSquare, MoreHorizontal, Play, Plus, RefreshCw, RotateCcw, Search, Trash2, Upload, Workflow, X, type LucideIcon } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { cn } from "@/lib/utils"
import { fileErrorMessage, FileRequestError } from "@/lib/crew-files/errors"
import { crewContentPath, DROP_REFUSAL_TEXT, dropTarget, fileDropRefusal } from "@/lib/crew-files/paths"
import { uploadCrewFile, UploadConflict, type UploadOutcome } from "@/lib/crew-files/upload"
import {
  fileActivity, keepBothName, listFolder, makeFolder, moveItem, parentKey, restoreItem, trashItem,
  type CrewFileItem, type FileAction, type FileEvent,
} from "@/lib/crew-files/api"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"
import { useFilesLive } from "@/hooks/use-files-live"
import { openAttachmentAsSheet } from "./attachment-preview"
import {
  attachmentsKey, chatAttachmentHref, craftAppOf, listChatAttachments, looseAttachmentFiles, type ChatAttachment, groupOrigins, listAgentChats, listAgentRuns, listChatFiles, ORIGIN_GROUPS, splitWorkingFiles, whenLabel,
  type AgentOrigins, type ChatFile, type ChatFolder, type OriginChat, type OriginGroupId, type OriginInstance, type OriginRun,
} from "@/lib/crew-files/origins"

import {
  ContextMenu, CrewFiles, formatSize, formatWhen, freeFolderName, has, MenuButton, MenuShell, NameEditor, OpDialog,
  type CrewFileRef, type CrewFilesProps, type Dialog, type MenuState,
} from "./crew-files"
import { fileKindIcon } from "./file-kind"
import { PlaceFace } from "./place-face"
import { buildPlaces, isRunPlatformFile, placeOf, type Place } from "./places"
import { uploadStatus } from "./status"

type FolderState = { items: CrewFileItem[] | null; actions: FileAction[] | null; error: string | null }
type Status = { kind: "busy" | "done" | "failed" | "hint"; text: string; action?: { label: string; run: () => void } } | null
type Editing = { kind: "new-folder"; parent: string; initial: string } | { kind: "rename"; item: CrewFileItem } | null
type Choice = "keep" | "replace" | "skip"
type Pending = { files: File[]; target: string }

type Entry =
  | { type: "section"; place: Place; count: number | null }
  | { type: "row"; item: CrewFileItem; depth: number; place: Place; hint?: string; when?: string; versions?: { key: string; count: number }; version?: string }
  | { type: "note"; key: string; text: string; depth: number; tone?: "error" | "busy" }
  | { type: "new-folder"; parent: string; depth: number; initial: string }
  | { type: "group"; key: string; depth: number; label: string; icon: LucideIcon; count?: string; tag?: string; pill?: { label: string; tone: "live" | "bad" | "muted" }; title?: string; full?: boolean }
  | { type: "more"; key: string; depth: number; text: string }
  | { type: "attachment"; att: ChatAttachment; depth: number }

/** How many files of a chat show before the rest fold under one row. */
const CHAT_FILES_CAP = 40
/** How many instances a group shows before "Show all … in Crews › Files". */
const GROUP_CAP = 6
const GROUP_ICON: Record<OriginGroupId, LucideIcon> = { chats: MessageSquare, routines: Workflow, issues: CircleDot, auto: CalendarClock }
type Origins = { status: "loading" } | { status: "error"; message: string } | { status: "ready"; groups: AgentOrigins; totals: Record<OriginGroupId, number>; truncated: boolean }
function transientListingError(error: unknown) {
  return error instanceof FileRequestError && (error.status === 0 || error.status >= 500 || error.status === 408 || error.status === 429)
}

type ChatListing = { latestHidden: boolean; key: string; controller: AbortController; pending?: () => void; busy: boolean }
type ChatFiles = { folder: ChatFolder | null; error: string | null }
type ChatAtts = { items: ChatAttachment[] | null; error: string | null }

const SCRIPT = /\.(sh|bash|zsh|fish|py|js|mjs|cjs|ts|rb|pl|php|ps1|bat|cmd)$/i

/** What the chat panel calls a place: the reader is in one chat with one agent. */
function sectionLabel(place: Place, agentName?: string | null): string {
  if (place.id === "chat") return "This chat"
  if (place.id === "shared") return "Crew shared"
  return agentName ? `${agentName}’s files` : "Agent’s files"
}


/**
 * The crew file explorer in the chat side panel (Harbor 4 explorer): This
 * chat (one folder: what people attached and what the agent made, however many
 * messages it took, each file once with its versions), the agent's files by origin
 * (other chats, routines, issues, schedules and webhooks, loose files) and the
 * crew's shared files, in one list, each saying who sees it. The origin tree
 * is read from the chats the reader may open; every file is still decided by the
 * crew file routes. Search and Upload are the only things always in view; a
 * file's actions wait on the file, and Trash waits one step away. How many runs
 * a chat took is never shown in it; Run records are on the agent's Files page.
 * Every button follows the actions the server allows on that item.
 */
export function CrewFilesPanel(props: Omit<CrewFilesProps, "layout" | "initialPlace" | "lockPlace"> & {
  /** Crews › agent › Files: the same explorer at full height, every group listed whole. */
  page?: boolean
  /** Opens a chat attachment's preview in the chat; without it an attachment downloads. */
  onPreviewAttachment?: (att: ChatAttachment, opener: HTMLElement) => void
  /** The ids of this chat's attachments once listed, so a strip above can leave them out. */
  onChatAttachmentIds?: (ids: string[]) => void
}) {
  const { workspaceId, crewId } = props
  const cap = props.page ? Number.POSITIVE_INFINITY : GROUP_CAP
  const places = useMemo(() => buildPlaces({ crewId, crewName: props.crewName, agentSlug: props.agentSlug, agentName: props.agentName, chatId: props.chatId, agents: [], people: props.people }),
    [crewId, props.crewName, props.agentSlug, props.agentName, props.chatId, props.people])
  // Harbor 4: This chat, then the agent's files by origin, then Crew shared.
  const sections = useMemo(() => (["chat", "home", "shared"] as const).map(id => places.find(p => p.id === id)).filter((p): p is Place => !!p), [places])
  const runsPlace = places.find(p => p.id === "runs")
  const label = useCallback((place: Place) => sectionLabel(place, props.agentName), [props.agentName])

  const [view, setView] = useState<"list" | "runs" | "trash">("list")
  // Logical groups (Other chats, a routine, a file's versions …) that are open.
  const [openGroups, setOpenGroups] = useState<ReadonlySet<string>>(new Set(["g:loose"]))
  const [origins, setOrigins] = useState<Origins>({ status: "loading" })
  const [chatFiles, setChatFiles] = useState<Record<string, ChatFiles>>({})
  const [chatAtts, setChatAtts] = useState<Record<string, ChatAtts>>({})
  const attLinks = useRef(new Map<string, HTMLAnchorElement>())
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set())
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set())
  const [folders, setFolders] = useState<Record<string, FolderState>>({})
  const [activity, setActivity] = useState<FileEvent[]>([])
  const [nonce, setNonce] = useState(0)
  const [query, setQuery] = useState("")
  const [hits, setHits] = useState<Record<string, CrewFileItem[]> | null>(null)
  const [showHidden, setShowHidden] = useState(false)
  const [selected, setSelected] = useState<string | null>(null)
  const [focusPath, setFocusPath] = useState<string | null>(null)
  const [editing, setEditing] = useState<Editing>(null)
  const [menu, setMenu] = useState<MenuState>(null)
  const [more, setMore] = useState<{ x: number; y: number } | null>(null)
  const [dialog, setDialog] = useState<Dialog>(null)
  const [status, setStatus] = useState<Status>(null)
  const [pending, setPending] = useState<Pending | null>(null)
  const [choices, setChoices] = useState<Record<string, Choice>>({})
  const [uploading, setUploading] = useState(false)
  const [failedFiles, setFailedFiles] = useState<Pending | null>(null)
  const [refused, setRefused] = useState<ReadonlySet<string>>(new Set())
  const [dropOn, setDropOn] = useState<string | null>(null)
  const rowRefs = useRef(new Map<string, HTMLButtonElement>())
  const loadedAt = useRef(new Map<string, number>())
  const focusAfterList = useRef<string | null>(null)
  const picker = useRef<HTMLInputElement>(null)
  const pickTarget = useRef<string | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const refresh = useCallback(() => setNonce(n => n + 1), [])
  // Runs starting and finishing, the agent writing files and new attachments show without a reload.
  useFilesLive({ crewId, agentId: props.agentId, agentSlug: props.agentSlug, chatId: props.chatId, onChange: refresh })
  const say = useCallback((text: string) => setStatus({ kind: "done", text }), [])
  const fail = useCallback((error: unknown, prefix = "") => setStatus({ kind: "failed", text: `${prefix}${fileErrorMessage(error)}` }), [])

  // ── Listings: each open section's root and each expanded folder ──────────
  const agentSlug = props.agentSlug
  const currentFiles = props.chatId ? chatFiles[props.chatId]?.folder?.files ?? null : null
  // The chats whose files are in view: this one, and each one opened in the tree.
  const wantedChats = useMemo(() => {
    const ids = new Set<string>()
    if (props.chatId) ids.add(props.chatId)
    if (origins.status === "ready") {
      for (const list of Object.values(origins.groups)) for (const inst of list) {
        if (!openGroups.has(`g:inst:${inst.key}`)) continue
        if (inst.chats.length === 1) ids.add(inst.chats[0].id)
        else for (const chat of inst.chats.slice(0, cap)) if (openGroups.has(`g:chat:${chat.id}`)) ids.add(chat.id)
      }
    }
    return [...ids]
  }, [props.chatId, origins, openGroups, cap])
  // Attachments older chats kept as files; this chat's are its section's own listing.
  const logicalKeys = useMemo(() => agentSlug ? wantedChats.filter(id => id !== props.chatId).map(id => attachmentsKey(crewId, agentSlug, id)) : [],
    [agentSlug, crewId, wantedChats, props.chatId])
  const isAttachments = useCallback((key: string) => !!agentSlug && key.startsWith(`${crewId}/${agentSlug}/attachments/`), [crewId, agentSlug])
  const isRunRecord = useCallback((key: string) => !!agentSlug && key.startsWith(`${crewId}/${agentSlug}/runs/`), [crewId, agentSlug])
  const wanted = useMemo(() => {
    const keys = sections.filter(s => !closed.has(s.id)).map(s => s.root)
    keys.push(...logicalKeys)
    for (const key of expanded) keys.push(key)
    if (pending) keys.push(pending.target)
    return [...new Set(keys)]
  }, [sections, closed, expanded, pending, logicalKeys])
  const wantedKey = wanted.join("\n")
  useEffect(() => {
    for (const key of wanted) {
      if (loadedAt.current.get(key) === nonce) continue
      loadedAt.current.set(key, nonce)
      const section = sections.find(s => s.root === key)
      // A chat keeps each attachment in a folder named by its id. Nobody
      // reads those ids, so This chat lists the files themselves.
      const flat = section?.id === "chat" || isAttachments(key)
      listFolder({ workspaceId, crewId, folderKey: key, recursive: flat })
        .then(listing => {
          if (!alive.current || loadedAt.current.get(key) !== nonce) return
          const hidden = new Set(section?.hidden ?? [])
          const items = flat ? listing.items.filter(i => !i.is_dir) : listing.items.filter(i => !(i.is_dir && hidden.has(i.name.toLowerCase())))
          setFolders(f => ({ ...f, [key]: { items, actions: listing.folderActions, error: null } }))
        })
        .catch(error => {
          if (!alive.current || loadedAt.current.get(key) !== nonce) return
          // A place nobody wrote into yet has no folder: empty, not an error.
          const empty = error instanceof FileRequestError && error.status === 404 && (!!section || isAttachments(key))
          setFolders(f => ({ ...f, [key]: { items: empty ? [] : flat ? null : f[key]?.items ?? null, actions: empty || flat ? null : f[key]?.actions ?? null, error: empty ? null : fileErrorMessage(error) } }))
        })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- keyed on the set of folders and the refresh count
  }, [wantedKey, nonce, workspaceId, crewId])

  // Who wrote what, for the New mark on a file the agent made in the last day.
  useEffect(() => {
    const controller = new AbortController()
    Promise.all(sections.map(s => fileActivity({ workspaceId, crewId, key: s.root, signal: controller.signal }).catch(() => [] as FileEvent[])))
      .then(lists => { if (!controller.signal.aborted) setActivity(lists.flat()) })
    return () => controller.abort()
  }, [sections, workspaceId, crewId, nonce])
  const newPaths = useMemo(() => {
    const seen = new Set<string>()
    const fresh = new Set<string>()
    for (const ev of activity) {
      const key = ev.to ?? ev.path
      if (seen.has(key)) continue
      seen.add(key)
      if (ev.actor_kind === "agent" && Date.now() - Date.parse(ev.at) < 86_400_000) fresh.add(key)
    }
    return fresh
  }, [activity])

  // ── The agent's files by origin: chats the reader may open, sorted by where they came from ──
  const agentId = props.agentId
  useEffect(() => {
    if (!agentId || !agentSlug) return
    const controller = new AbortController()
    setOrigins(o => o.status === "ready" ? o : { status: "loading" })
    const signal = controller.signal
    Promise.all([
      listAgentChats({ workspaceId, agentId, kinds: ["direct", "agent"], signal }),
      listAgentChats({ workspaceId, agentId, kinds: ["routine"], signal }),
      listAgentChats({ workspaceId, agentId, kinds: ["issue"], signal }),
      listAgentRuns({ workspaceId, agentId, signal }).catch(() => [] as OriginRun[]),
    ]).then(([direct, machine, issues, runs]) => {
      if (signal.aborted) return
      const groups = groupOrigins([...direct.chats, ...machine.chats, ...issues.chats], runs, props.chatId)
      const truncated = direct.total > direct.chats.length || machine.total > machine.chats.length || issues.total > issues.chats.length
      setOrigins({ status: "ready", groups, truncated, totals: {
        chats: Math.max(groups.chats.length, direct.total - (direct.chats.some(c => c.id === props.chatId) ? 1 : 0)),
        // Routines and schedules are counted from the newest 100 chats they made; a longer history says so with "Show all".
        routines: groups.routines.length,
        issues: Math.max(groups.issues.length, issues.total),
        auto: groups.auto.length,
      } })
    }).catch(error => { if (!signal.aborted) setOrigins({ status: "error", message: fileErrorMessage(error) }) })
    return () => controller.abort()
  }, [workspaceId, agentId, agentSlug, props.chatId, nonce])

  // The files of the open chat, and of each chat opened in the tree.
  // One listing per chat at a time. While it runs, replace the pending
  // refresh with the newest one, including its hidden-files preference.
  const listings = useRef(new Map<string, ChatListing>())
  useEffect(() => {
    const active = listings.current
    return () => {
      for (const entry of active.values()) entry.controller.abort()
      active.clear()
    }
  }, [workspaceId, agentId])
  useEffect(() => {
    if (!agentId) return
    const active = listings.current
    for (const [id, entry] of active) {
      if (!wantedChats.includes(id)) {
        entry.controller.abort()
        active.delete(id)
      }
    }
    for (const chatId of wantedChats) {
      const key = `${nonce}:${showHidden}`
      const previous = active.get(chatId)
      if (previous?.key === key) continue
      const start = () => {
        const controller = new AbortController()
        const { signal } = controller
        const entry: ChatListing = { key, controller, busy: true, latestHidden: showHidden }
        active.set(chatId, entry)
        const args = { workspaceId, agentId, chatId, signal }
        setChatFiles(c => c[chatId] ? c : { ...c, [chatId]: { folder: null, error: null } })
        setChatAtts(c => c[chatId] ? c : { ...c, [chatId]: { items: null, error: null } })
        const files = listChatFiles({ ...args, hidden: showHidden })
          .then(folder => {
            if (!signal.aborted && entry.latestHidden === showHidden) {
              setChatFiles(c => ({ ...c, [chatId]: { folder, error: null } }))
            }
          })
          .catch(error => {
            if (signal.aborted || (entry.latestHidden !== showHidden && transientListingError(error))) return
            setChatFiles(c => ({ ...c, [chatId]: {
              folder: transientListingError(error) ? c[chatId]?.folder ?? null : null,
              error: fileErrorMessage(error),
            } }))
          })
        const attachments = listChatAttachments(args)
          .then(items => { if (!signal.aborted) setChatAtts(c => ({ ...c, [chatId]: { items, error: null } })) })
          .catch(error => {
            if (signal.aborted) return
            setChatAtts(c => ({ ...c, [chatId]: {
              items: transientListingError(error) ? c[chatId]?.items ?? null : null,
              error: fileErrorMessage(error),
            } }))
          })
        void Promise.all([files, attachments]).then(() => {
          if (signal.aborted) return
          if (entry.pending) entry.pending()
          else entry.busy = false
        })
      }
      if (previous?.busy) {
        previous.key = key
        previous.latestHidden = showHidden
        previous.pending = start
      } else start()
    }
  }, [wantedChats, workspaceId, agentId, nonce, showHidden])
  const currentAtts = props.chatId ? chatAtts[props.chatId]?.items ?? null : null
  const onChatAttachmentIds = props.onChatAttachmentIds
  useEffect(() => { if (currentAtts) onChatAttachmentIds?.(currentAtts.map(a => a.id)) }, [currentAtts, onChatAttachmentIds])
  // An attachment opens as a preview in the chat and creates nothing (owner decision 2026-12-16); without a chat it downloads.
  const openAttachment = (att: ChatAttachment, opener: HTMLElement) => {
    if (props.onPreviewAttachment) props.onPreviewAttachment(att, opener)
    else attLinks.current.get(att.id)?.click()
  }
  // The explicit action, and the only one, that makes the crew's Sheet (an Artifacts item) from a chat workbook.
  const shareAsSheet = async (att: ChatAttachment) => {
    setStatus({ kind: "busy", text: `Opening ${att.filename} as a Sheet…` })
    const refusal = await openAttachmentAsSheet(workspaceId, crewId, att)
    setStatus(refusal ? { kind: "failed", text: refusal } : null)
  }
  const toggleGroup = useCallback((key: string) => setOpenGroups(set => {
    const next = new Set(set)
    if (next.has(key)) next.delete(key); else next.add(key)
    return next
  }), [])
  // Search looks through every section, folders included.
  useEffect(() => {
    const text = query.trim().toLowerCase()
    if (!text) { setHits(null); return }
    const controller = new AbortController()
    const timer = setTimeout(() => {
      const read = (key: string) => listFolder({ workspaceId, crewId, folderKey: key, recursive: true, signal: controller.signal }).then(l => l.items).catch(() => [] as CrewFileItem[])
      Promise.all(sections.map(s => read(s.root)))
        .then(lists => {
          if (controller.signal.aborted) return
          const out: Record<string, CrewFileItem[]> = {}
          sections.forEach((s, i) => {
            const skip = (s.hidden ?? []).map(h => `${s.root}/${h}/`)
            out[s.id] = lists[i].filter(item => item.name.toLowerCase().includes(text) && !skip.some(prefix => `${item.path}/`.startsWith(prefix)))
          })
          setHits(out)
        })
    }, 200)
    return () => { clearTimeout(timer); controller.abort() }
  }, [query, sections, workspaceId, crewId, nonce])

  // Dotfiles and the instruction files the platform writes into every run stay out of sight until Show hidden files.
  const runsRoot = runsPlace?.root
  const visible = useCallback((item: CrewFileItem) => showHidden || (!item.name.startsWith(".") && !isRunPlatformFile(runsRoot, item.path)), [showHidden, runsRoot])
  const sorted = (items: CrewFileItem[]) => [...items].filter(visible)
    .sort((a, b) => a.is_dir !== b.is_dir ? (a.is_dir ? -1 : 1) : a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }))

  const entries = useMemo(() => {
    const out: Entry[] = []
    const walk = (key: string, depth: number, place: Place) => {
      const state = folders[key]
      if (editing?.kind === "new-folder" && editing.parent === key) out.push({ type: "new-folder", parent: key, depth, initial: editing.initial })
      if (!state || (state.items === null && !state.error)) { out.push({ type: "note", key: `load:${key}`, text: "Loading…", depth, tone: "busy" }); return }
      if (state.error) { out.push({ type: "note", key: `err:${key}`, text: `This folder couldn’t be listed: ${state.error}`, depth, tone: "error" }); return }
      const items = sorted(state.items ?? [])
      if (!items.length && !(editing?.kind === "new-folder" && editing.parent === key)) {
        out.push({ type: "note", key: `empty:${key}`, depth, text: place.id === "chat" && key === place.root ? "Files sent in this chat show up here." : key === place.root ? "Nothing here yet." : "Empty folder." })
      }
      for (const item of items) {
        out.push({ type: "row", item, depth, place })
        if (item.is_dir && expanded.has(item.path)) walk(item.path, depth + 1, place)
      }
    }
    const fileCount = (key: string) => {
      const items = folders[key]?.items
      return items ? items.filter(i => !i.is_dir && visible(i)).length : null
    }
    const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`
    // A chat's attachments: its stored rows, plus files an older chat left in its folder that no row names.
    const attCount = (chatId: string, key: string): number | null => {
      const rows = chatAtts[chatId]?.items
      if (!rows) return null
      return rows.length + looseAttachmentFiles(rows, folders[key]?.items).filter(visible).length
    }
    const group = (g: Omit<Extract<Entry, { type: "group" }>, "type">) => { out.push({ type: "group", ...g }); return openGroups.has(g.key) }
    // A file the agent made: its newest version, and under it the older ones once asked for.
    const chatFileRow = (chatId: string, file: ChatFile, depth: number, place: Place) => {
      const key = `g:versions:${chatId}:${file.relPath}`
      const folder = file.relPath.slice(0, -file.name.length - 1)
      const total = file.versions.length + 1
      out.push({ type: "row", item: file, depth, place, hint: folder || undefined, when: formatWhen(file.mod_time), versions: total > 1 ? { key, count: total } : undefined })
      if (total > 1 && openGroups.has(key)) file.versions.forEach((item, i) => out.push({ type: "row", item, depth: depth + 1, place, version: `Version ${total - 1 - i}`, when: whenLabel(item.mod_time ?? "") }))
    }
    // One chat is one folder: what people attached and what the agent made, newest first. Its runs are never listed.
    const chatFolderRows = (chatId: string, attKey: string, depth: number, attPlace: Place, filePlace: Place, empty: string) => {
      const atts = chatAtts[chatId]
      const made = chatFiles[chatId]
      if (atts?.error) out.push({ type: "note", key: `err:att:${chatId}`, text: `Attachments couldn’t be listed: ${atts.error}`, depth, tone: "error" })
      if (made?.error) out.push({ type: "note", key: `err:files:${chatId}`, text: `Files couldn’t be listed: ${made.error}`, depth, tone: "error" })
      const loading = !atts || !made || (!atts.items && !atts.error) || (!made.folder && !made.error)
      const { results, working } = splitWorkingFiles((made?.folder?.files ?? []).filter(visible))
      const time = (iso?: string) => Date.parse(iso ?? "") || 0
      const list: { at: number; push: (depth: number) => void }[] = [
        ...(atts?.items ?? []).map(att => ({ at: time(att.modifiedAt ?? att.createdAt), push: (d: number) => { out.push({ type: "attachment", att, depth: d }) } })),
        ...looseAttachmentFiles(atts?.items ?? [], folders[attKey]?.items).filter(visible).map(item => ({ at: time(item.mod_time), push: (d: number) => { out.push({ type: "row", item, depth: d, place: attPlace }) } })),
        ...results.map(file => ({ at: time(file.mod_time), push: (d: number) => chatFileRow(chatId, file, d, filePlace) })),
      ].sort((a, b) => b.at - a.at)
      for (const row of list.slice(0, CHAT_FILES_CAP)) row.push(depth)
      const older = list.slice(CHAT_FILES_CAP)
      if (older.length && group({ key: `g:older:${chatId}`, depth, label: "Older files", icon: History, count: String(older.length) })) for (const row of older) row.push(depth + 1)
      if (working.length && group({ key: `g:working:${chatId}`, depth, label: "Working files", icon: Folder, count: String(working.length), title: "Scripts and logs the agent worked with" })) for (const file of working) chatFileRow(chatId, file, depth + 1, filePlace)
      if (made?.folder?.truncated) out.push({ type: "note", key: `cut:${chatId}`, text: "Only the newest files are listed here.", depth })
      if (loading) out.push({ type: "note", key: `load:files:${chatId}`, text: "Loading…", depth, tone: "busy" })
      else if (!list.length && !working.length && !atts.error && !made.error) out.push({ type: "note", key: `empty:${chatId}`, text: empty, depth })
    }
    const chatRows = (chat: OriginChat, depth: number) => {
      const attKey = attachmentsKey(crewId, agentSlug!, chat.id)
      const place = placeOf(places, attKey) ?? sections[0]
      chatFolderRows(chat.id, attKey, depth, place, runsPlace ? { ...runsPlace, who: "that chat’s participants" } : place, "No files in this chat yet.")
    }
    const instanceRows = (inst: OriginInstance, depth: number) => {
      const meta = inst.chats.length > 1 ? plural(inst.chats.length, "run") : whenLabel(inst.lastAt)
      const open = group({ key: `g:inst:${inst.key}`, depth, label: inst.label, icon: inst.key.startsWith("chat:") ? MessageSquare : inst.key.startsWith("issue:") ? CircleDot : inst.key.startsWith("routine:") ? Workflow : CalendarClock,
        count: meta, tag: inst.tag, pill: inst.failing ? { label: "Failing", tone: "bad" } : undefined })
      if (!open) return
      if (inst.chats.length === 1) { chatRows(inst.chats[0], depth + 1); return }
      // A routine or a schedule makes one chat per run: each is a row named by when it ran.
      const shown = inst.chats.slice(0, cap)
      for (const chat of shown) if (group({ key: `g:chat:${chat.id}`, depth: depth + 1, label: whenLabel(chat.startedAt || chat.lastAt), icon: Play })) chatRows(chat, depth + 2)
      if (inst.chats.length > shown.length) out.push({ type: "more", key: `more:${inst.key}`, depth: depth + 1, text: `Show all ${inst.chats.length} in Crews › Files` })
    }

    const text = query.trim().toLowerCase()
    const foundAtts = hits && text ? (currentAtts ?? []).filter(a => a.filename.toLowerCase().includes(text)) : []
    for (const place of sections) {
      if (hits) {
        const foundFiles = place.id === "chat" ? (currentFiles ?? []).filter(f => visible(f) && f.name.toLowerCase().includes(text)) : []
        // An attachment row and its file in the chat's folder are one file: the row wins.
        const found = sorted(place.id === "chat" ? looseAttachmentFiles(foundAtts, hits[place.id] ?? []) : hits[place.id] ?? [])
        if (place.id === "chat" && !found.length && !foundAtts.length && !foundFiles.length) continue
        out.push({ type: "section", place, count: found.length + (place.id === "chat" ? foundAtts.length + foundFiles.length : 0) })
        if (place.id === "chat") for (const att of foundAtts) out.push({ type: "attachment", att, depth: 0 })
        if (props.chatId) for (const file of foundFiles) chatFileRow(props.chatId, file, 0, place)
        for (const item of found) out.push({ type: "row", item, depth: 0, place, hint: parentKey(item.path).slice(place.root.length + 1) || undefined })
        continue
      }
      if (place.id === "chat") {
        const attached = props.chatId ? attCount(props.chatId, place.root) : fileCount(place.root)
        const made = currentFiles?.filter(visible).length ?? null
        out.push({ type: "section", place, count: attached === null ? made : attached + (made ?? 0) })
        if (closed.has(place.id)) continue
        if (props.chatId && props.agentId) chatFolderRows(props.chatId, place.root, 0, place, place, "Files sent in this chat, and the ones the agent makes, show up here.")
        else walk(place.root, 0, place)
        continue
      }
      if (place.id === "home" && agentSlug && props.agentId) {
        out.push({ type: "section", place, count: null })
        if (closed.has(place.id)) continue
        if (origins.status === "loading") out.push({ type: "note", key: "load:origins", text: "Loading…", depth: 0, tone: "busy" })
        else if (origins.status === "error") out.push({ type: "note", key: "err:origins", text: `${label(place)} couldn’t be sorted by origin: ${origins.message}`, depth: 0, tone: "error" })
        else for (const g of ORIGIN_GROUPS) {
          const list = origins.groups[g.id]
          if (!list.length) continue
          if (!group({ key: `g:${g.id}`, depth: 0, label: g.label, icon: GROUP_ICON[g.id], count: String(origins.totals[g.id]), full: true })) continue
          for (const inst of list.slice(0, cap)) instanceRows(inst, 1)
          const cut = origins.truncated && (g.id === "routines" || g.id === "auto")
          if (list.length > cap || origins.totals[g.id] > list.length || cut) out.push({ type: "more", key: `more:${g.id}`, depth: 1, text: props.page ? "Only the newest 100 are listed here." : cut ? "Show all in Crews › Files" : `Show all ${origins.totals[g.id]} in Crews › Files` })
        }
        const loose = folders[place.root]?.items
        if (group({ key: "g:loose", depth: 0, label: "Loose files", icon: Folder, count: loose ? plural(loose.filter(visible).length, "item") : undefined, title: "Files in the agent’s home that no chat, routine or issue made" })) walk(place.root, 1, place)
        continue
      }
      const state = folders[place.root]
      out.push({ type: "section", place, count: state?.items ? state.items.filter(visible).length : null })
      if (!closed.has(place.id)) walk(place.root, 0, place)
    }
    return out
    // eslint-disable-next-line react-hooks/exhaustive-deps -- sorted depends on visible only
  }, [sections, folders, expanded, closed, hits, editing, visible, openGroups, origins, chatFiles, chatAtts, currentAtts, query, currentFiles, places, runsPlace, agentSlug, crewId, props.chatId, props.agentId])

  const rows = useMemo(() => entries.filter((e): e is Extract<Entry, { type: "row" }> => e.type === "row"), [entries])
  const selectedRow = rows.find(r => r.item.path === selected) ?? null
  const tabStop = rows.some(r => r.item.path === focusPath) ? focusPath : rows[0]?.item.path ?? null

  useEffect(() => {
    const key = focusAfterList.current
    if (!key || !rows.some(r => r.item.path === key)) return
    focusAfterList.current = null
    setFocusPath(key)
    requestAnimationFrame(() => rowRefs.current.get(key)?.focus())
  }, [rows])

  // ── Where a person may write ─────────────────────────────────────────────
  const writable = useCallback((key: string): boolean => {
    if (!dropTarget(crewId, key).ok) return false
    const section = placeOf(sections, key)
    if (!section || refused.has(section.root)) return false
    const state = folders[key] ?? folders[section.root]
    if (state?.actions) return state.actions.includes("write")
    // No answer yet for this folder: the server still decides on the upload itself.
    return section.id !== "chat"
  }, [crewId, sections, folders, refused])
  const destinations = useMemo(() => sections.filter(s => writable(s.root)), [sections, writable])
  const defaultTarget = destinations.find(d => d.id === "home")?.root ?? destinations[0]?.root ?? null
  const targetLabel = useCallback((key: string) => {
    const section = placeOf(sections, key)
    return section && key === section.root ? label(section) : `the ${key.split("/").pop()} folder`
  }, [sections, label])

  // Where the file is, in words: "Alex’s files › Test › Test", not the storage key.
  const whereOf = (item: CrewFileItem) => {
    if (isRunRecord(item.path)) {
      const here = currentFiles?.some(f => f.path === item.path || f.versions.some(v => v.path === item.path))
      return here ? "This chat · visible to chat participants" : "Another chat · visible to its participants"
    }
    const place = placeOf(sections, item.path)
    if (!place) return undefined
    const inner = parentKey(item.path).slice(place.root.length + 1)
    return [label(place), ...(inner ? inner.split("/") : [])].join(" › ") + ` · visible to ${place.who}`
  }
  const fileRef = (item: CrewFileItem): CrewFileRef => ({ path: crewContentPath(crewId, item.path) ?? item.path, name: item.name, size: item.size, crewId, canEdit: has(item, "write"), where: whereOf(item) })
  const downloadHref = (item: CrewFileItem) => `/api/v1/crews/${encodeURIComponent(crewId)}/files/download?workspace_id=${encodeURIComponent(workspaceId)}&path=${encodeURIComponent(crewContentPath(crewId, item.path) ?? item.path)}`

  // ── Operations ───────────────────────────────────────────────────────────
  const toggleFolder = (key: string, open?: boolean) => setExpanded(set => {
    const next = new Set(set)
    if (open ?? !next.has(key)) next.add(key); else next.delete(key)
    return next
  })
  const openFile = (item: CrewFileItem) => {
    const opener = rowRefs.current.get(item.path)
    setSelected(item.path)
    if (props.onPreviewFile && opener) props.onPreviewFile(fileRef(item), opener)
  }
  const activate = (item: CrewFileItem) => {
    setFocusPath(item.path)
    if (item.is_dir) { toggleFolder(item.path); return }
    setSelected(item.path)
  }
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
  const copyTo = async (item: CrewFileItem, folderKey: string, where: string) => {
    try {
      let name = item.name
      try {
        await moveItem({ workspaceId, crewId, from: item.path, to: `${folderKey}/${name}`, copy: true })
      } catch (error) {
        if (!(error instanceof FileRequestError && error.status === 409)) throw error
        name = keepBothName(item.name, new Set([item.name, ...(folders[folderKey]?.items ?? []).map(i => i.name)]))
        await moveItem({ workspaceId, crewId, from: item.path, to: `${folderKey}/${name}`, copy: true })
      }
      say(`${name} is copied to ${where}. The original stays where it was.`)
      refresh()
    } catch (error) { fail(error, `${item.name} wasn’t copied: `) }
  }
  const duplicate = async (item: CrewFileItem) => {
    try {
      const parent = parentKey(item.path)
      const name = keepBothName(item.name, new Set((folders[parent]?.items ?? [item]).map(i => i.name)))
      await moveItem({ workspaceId, crewId, from: item.path, to: `${parent}/${name}`, copy: true })
      say(`${name} is a copy of ${item.name}.`)
      refresh()
    } catch (error) { fail(error, `${item.name} wasn’t duplicated: `) }
  }
  const startNewFolder = (parent: string) => {
    const section = placeOf(sections, parent)
    if (!section) return
    setQuery("")
    setMenu(null)
    setClosed(set => { const next = new Set(set); next.delete(section.id); return next })
    if (parent !== section.root) toggleFolder(parent, true)
    setEditing({ kind: "new-folder", parent, initial: freeFolderName(new Set((folders[parent]?.items ?? []).map(i => i.name))) })
  }
  const stopEditing = () => {
    const back = editing?.kind === "rename" ? editing.item.path : null
    setEditing(null)
    if (back) requestAnimationFrame(() => rowRefs.current.get(back)?.focus())
  }
  const createFolder = async (parent: string, name: string) => {
    await makeFolder({ workspaceId, crewId, folderKey: `${parent}/${name}` })
    focusAfterList.current = `${parent}/${name}`
    setEditing(null)
    say(`${name} is created in ${targetLabel(parent)}.`)
    refresh()
  }
  const renameTo = async (item: CrewFileItem, name: string) => {
    const to = `${parentKey(item.path)}/${name}`
    await moveItem({ workspaceId, crewId, from: item.path, to, etag: item.etag })
    focusAfterList.current = to
    setEditing(null)
    if (selected === item.path) setSelected(to)
    say(`${item.name} is renamed to ${name}.`)
    refresh()
  }

  // ── Upload: where it goes and what happens to each file, before any byte is sent ──
  const askUpload = (files: File[], target: string | null) => {
    if (!files.length) return
    if (!target) { setStatus({ kind: "hint", text: "Read-only: you can open and download files here, not upload." }); return }
    setChoices({})
    setPending({ files, target })
  }
  const picked = (event: ChangeEvent<HTMLInputElement>) => {
    const files = [...(event.target.files ?? [])]
    event.target.value = ""
    askUpload(files, pickTarget.current ?? defaultTarget)
    pickTarget.current = null
  }
  const pick = (target?: string) => { pickTarget.current = target ?? null; picker.current?.click() }

  const existing = (target: string, name: string) => (folders[target]?.items ?? []).find(i => i.name === name) ?? null
  const fileCheck = (file: File, target: string): { state: "ready" | "script" | "taken" | "blocked"; text: string; item?: CrewFileItem } => {
    if (file.size > uploadLimitBytes(file.name)) return { state: "blocked", text: `${formatSize(file.size)} is over the ${formatSize(uploadLimitBytes(file.name))} limit. It won’t be uploaded.` }
    const refusal = fileDropRefusal(crewId, target, file.name)
    if (refusal) return { state: "blocked", text: DROP_REFUSAL_TEXT[refusal] }
    const item = existing(target, file.name)
    if (item) return { state: "taken", text: item.is_dir ? "A folder has this name." : "This name is taken here.", item }
    if (SCRIPT.test(file.name)) return { state: "script", text: "Script. It is saved as a file; uploading doesn’t run it." }
    return { state: "ready", text: "Ready" }
  }

  const runUpload = async (files: File[], target: string, chosen: Record<string, Choice>) => {
    const where = targetLabel(target)
    setPending(null)
    setFailedFiles(null)
    setUploading(true)
    setStatus({ kind: "busy", text: files.length === 1 ? `Uploading ${files[0].name} to ${where}…` : `Uploading ${files.length} files to ${where}…` })
    const outcome: UploadOutcome = { succeeded: [], staged: [], failed: [] }
    const taken = new Set((folders[target]?.items ?? []).map(i => i.name))
    const renamed: string[] = []
    for (const file of files) {
      const check = fileCheck(file, target)
      const choice = chosen[file.name] ?? "keep"
      try {
        let result
        if (check.state === "taken" && choice === "replace") {
          result = await uploadCrewFile({ workspaceId, crewId, folderKey: target, file, onConflict: "replace", etag: check.item?.etag })
        } else {
          let name = check.state === "taken" ? keepBothName(file.name, taken) : file.name
          try {
            result = await uploadCrewFile({ workspaceId, crewId, folderKey: target, file, name, onConflict: "ask" })
          } catch (error) {
            // Someone took the name since the folder was listed: keep both, never overwrite unasked.
            if (!(error instanceof UploadConflict)) throw error
            name = keepBothName(file.name, new Set([...taken, file.name]))
            result = await uploadCrewFile({ workspaceId, crewId, folderKey: target, file, name, onConflict: "ask" })
          }
          taken.add(name)
          if (name !== file.name) renamed.push(name)
        }
        outcome.succeeded.push(file)
        if (result === "staged") outcome.staged.push(file)
      } catch (error) {
        const stale = error instanceof FileRequestError && error.status === 412
        outcome.failed.push({ file, message: stale ? `${file.name} changed since it was listed. Refresh and choose again.` : fileErrorMessage(error), status: error instanceof FileRequestError ? error.status : 0 })
      }
    }
    if (!alive.current) return
    setUploading(false)
    // A refusal from the server is its answer: this place is read-only for now.
    const section = placeOf(sections, target)
    if (section && outcome.failed.some(f => f.status === 403)) setRefused(set => new Set(set).add(section.root))
    const retryable = outcome.failed.filter(f => ![400, 403, 412, 413].includes(f.status)).map(f => f.file)
    if (retryable.length) setFailedFiles({ files: retryable, target })
    const result = uploadStatus(outcome, where, props.agentName || "the agent")
    const extra = renamed.length ? ` Saved under a new name: ${renamed.join(", ")}.` : ""
    setStatus(result ? { kind: result.kind === "failed" ? "failed" : "done", text: result.text + extra } : null)
    if (outcome.succeeded.length) {
      if (section) {
        setClosed(set => { const next = new Set(set); next.delete(section.id); return next })
        if (target !== section.root) toggleFolder(target, true)
      }
      refresh()
    }
  }

  // ── Drag and drop ────────────────────────────────────────────────────────
  const onDragOver = (event: DragEvent, key: string | null) => {
    if (![...(event.dataTransfer?.types ?? [])].includes("Files")) return
    event.stopPropagation()
    const target = key ?? defaultTarget
    if (!target || !writable(target)) {
      if (event.dataTransfer) event.dataTransfer.dropEffect = "none"
      setDropOn(null)
      const refusal = key ? dropTarget(crewId, key) : null
      setStatus({ kind: "hint", text: refusal && !refusal.ok ? DROP_REFUSAL_TEXT[refusal.reason] : "Read-only: you can open and download files here, not upload." })
      return
    }
    event.preventDefault()
    if (dropOn !== target) setDropOn(target)
  }
  const onDrop = (event: DragEvent, key: string | null) => {
    event.preventDefault()
    event.stopPropagation()
    setDropOn(null)
    const target = key ?? defaultTarget
    if (!target || !writable(target)) {
      const refusal = key ? dropTarget(crewId, key) : null
      setStatus({ kind: "hint", text: refusal && !refusal.ok ? DROP_REFUSAL_TEXT[refusal.reason] : "Read-only: you can open and download files here, not upload." })
      return
    }
    askUpload([...(event.dataTransfer?.files ?? [])], target)
  }

  // ── Keyboard ─────────────────────────────────────────────────────────────
  const focusRow = (index: number) => {
    const row = rows[index]
    if (!row) return
    setFocusPath(row.item.path)
    rowRefs.current.get(row.item.path)?.focus()
  }
  const onTreeKey = (event: ReactKeyboardEvent) => {
    const index = rows.findIndex(r => r.item.path === tabStop)
    const row = rows[index]
    switch (event.key) {
      case "ArrowDown": event.preventDefault(); focusRow(Math.min(rows.length - 1, index + 1)); break
      case "ArrowUp": event.preventDefault(); focusRow(Math.max(0, index - 1)); break
      case "Home": event.preventDefault(); focusRow(0); break
      case "End": event.preventDefault(); focusRow(rows.length - 1); break
      case "ArrowRight": if (row?.item.is_dir && !expanded.has(row.item.path)) { event.preventDefault(); toggleFolder(row.item.path, true) } break
      case "ArrowLeft": if (row?.item.is_dir && expanded.has(row.item.path)) { event.preventDefault(); toggleFolder(row.item.path, false) } break
      case "Enter": if (row) { event.preventDefault(); if (row.item.is_dir) toggleFolder(row.item.path); else openFile(row.item) } break
      case "F2": if (row && has(row.item, "organize")) { event.preventDefault(); setEditing({ kind: "rename", item: row.item }) } break
      case "Delete": if (row && has(row.item, "organize")) { event.preventDefault(); void trashOne(row.item) } break
      case "Escape":
        if (menu) setMenu(null)
        else if (selected) setSelected(null)
        else if (query) setQuery("")
        break
      case "ContextMenu":
        if (row) { event.preventDefault(); const el = rowRefs.current.get(row.item.path); const r = el?.getBoundingClientRect(); setMenu({ item: row.item, x: r?.left ?? 0, y: r?.bottom ?? 0, opener: el ?? null }) }
        break
    }
  }

  // ── Run records and Trash: one step away, each with its way back ─────────
  if (view !== "list") {
    return <div className="flex h-full min-h-0 flex-col text-sm" data-testid="crew-files" data-layout="narrow" data-view={view}>
      <header className="flex items-center gap-1.5 border-b px-2 py-1.5">
        <button type="button" onClick={() => setView("list")} aria-label="Back to files" className="inline-flex h-7 items-center gap-1 rounded-md px-1.5 text-xs text-muted-foreground hover:bg-accent hover:text-foreground">
          <ArrowLeft className="size-3.5" aria-hidden />Files</button>
        <h3 className="text-sm font-medium">{view === "runs" ? "Run records" : "Trash"}</h3>
      </header>
      <div className="min-h-0 flex-1"><CrewFiles {...props} key={view} layout="narrow" lockPlace={view} onExpand={undefined} /></div>
    </div>
  }

  const iconButton = "grid size-8 shrink-0 place-items-center rounded-md border text-muted-foreground hover:bg-accent hover:text-foreground"
  const toolbar = <div className="flex items-center gap-1.5">
    <label className="relative flex min-w-0 flex-1 items-center">
      <Search className="pointer-events-none absolute left-2.5 size-3.5 text-muted-foreground" aria-hidden />
      <input type="search" value={query} onChange={e => setQuery(e.target.value)} placeholder="Search files" aria-label="Search files"
        className="h-8 w-full min-w-0 rounded-md border bg-background py-1 pl-8 pr-2 text-sm" />
    </label>
    <input ref={picker} type="file" multiple hidden onChange={picked} data-testid="crew-files-picker" />
    {defaultTarget
      ? <button type="button" onClick={() => pick()} className="inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md bg-primary px-2.5 text-xs font-medium text-primary-foreground hover:bg-primary/90">
        <Upload className="size-3.5" aria-hidden />Upload</button>
      : <span data-testid="crew-files-readonly" title="You can open and download files here, not change them."
        className="inline-flex h-8 shrink-0 items-center gap-1 rounded-md bg-muted px-2 text-xs text-muted-foreground"><Lock className="size-3" aria-hidden />Read-only</span>}
    <button type="button" aria-label="More file actions" aria-haspopup="menu" title="More" className={iconButton}
      onClick={e => { e.stopPropagation(); const r = e.currentTarget.getBoundingClientRect(); setMenu(null); setMore(more ? null : { x: r.right - 200, y: r.bottom + 4 }) }}>
      <MoreHorizontal className="size-3.5" aria-hidden /></button>
    {props.onExpand && <button type="button" onClick={props.onExpand} aria-label="Open the full file explorer" title="Open the full explorer in Crews" className={iconButton}>
      <Expand className="size-3.5" aria-hidden /></button>}
  </div>

  const indent = (depth: number) => ({ paddingLeft: `${4 + depth * 14}px` })
  const renderEntry = (entry: (typeof entries)[number]) => {
      if (entry.type === "section") {
        const { place } = entry
        const isClosed = closed.has(place.id) && !hits
        return <div key={`s:${place.id}`} data-section={place.id}
          onDragOver={e => onDragOver(e, place.root)} onDrop={e => onDrop(e, place.root)}
          className={cn("sticky top-0 z-[1] flex items-start gap-1 rounded-md bg-card", dropOn === place.root && "rounded-md ring-1 ring-primary/50")}>
          <button type="button" aria-expanded={!isClosed} onClick={() => setClosed(set => { const next = new Set(set); if (next.has(place.id)) next.delete(place.id); else next.add(place.id); return next })}
            className="flex min-w-0 flex-1 items-start gap-1.5 rounded-md px-1 py-0.5 text-left outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring">
            {isClosed ? <ChevronRight className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden /> : <ChevronDown className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />}
            <PlaceFace place={place} size={16} className="mt-px" />
            <span className="min-w-0 flex-1">
              <span className="flex items-baseline gap-1.5"><span className="text-xs font-semibold">{label(place)}</span>
                {entry.count !== null && <span className="text-micro tabular-nums text-muted-foreground">{entry.count}</span>}</span>
              <span className="block truncate text-micro text-muted-foreground" data-testid={`crew-files-audience-${place.id}`}>Visible to {place.who}</span>
            </span>
          </button>
        </div>
      }
      if (entry.type === "attachment") {
        const { att } = entry
        const Icon = fileKindIcon(att.filename)
        const app = craftAppOf(att.filename)
        const href = chatAttachmentHref(workspaceId, props.agentId ?? "", att.chatId, att.id)
        // Add to chat needs a file in the crew's tree; one stored by content address has none.
        const ref: CrewFileRef | null = att.storage === "output" && att.path && agentSlug ? { path: `${crewId}/${agentSlug}/${att.path}`, name: att.filename, size: att.size, crewId, where: "Attachments" } : null
        // Saved in its Craft application: the row shows that save's time and size, not the upload's. A Word document is
        // saved as its own model, whose size is not the .docx a download exports: the row then shows only the time.
        const when = formatWhen(att.modifiedAt ?? att.createdAt)
        const size = att.modifiedAt ? att.currentSize : att.size
        const edited = att.modifiedAt ? (att.modifiedBy ? `edited by ${att.modifiedBy}` : "edited") : null
        return <div key={`att:${att.id}`} data-attachment={att.id} className="group flex items-center rounded-md hover:bg-accent">
          <button type="button" role="treeitem" aria-level={entry.depth + 1} aria-selected={false} style={indent(entry.depth)} onClick={event => openAttachment(att, event.currentTarget)}
            title={[props.onPreviewAttachment ? "Preview" : "Download", att.uploadedBy && `attached by ${att.uploadedBy}`, edited].filter(Boolean).join(" · ")}
            className="flex min-w-0 flex-1 items-center gap-1.5 py-1.5 pr-1 text-left text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring">
            <span className="w-3 shrink-0" aria-hidden />
            <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 truncate">{att.filename}</span>
            {/* The name wins the row: when the panel narrows, the time goes first and the size stays. */}
            <span className="ml-auto shrink-0 pl-2 text-micro tabular-nums text-muted-foreground">
              {size === undefined
                ? when && <span data-testid="crew-files-when">{when}</span>
                : <>{when && <span data-testid="crew-files-when" className="hidden @[24rem]/files:inline">{when} · </span>}{formatSize(size)}</>}
            </span>
          </button>
          {app && <button type="button" onClick={() => void shareAsSheet(att)} aria-label={`Open ${att.filename} as Sheet in Artifacts`} title="Open as Sheet in Artifacts: makes the crew’s Sheet from this file"
            className="hidden size-7 shrink-0 place-items-center rounded-md text-muted-foreground coarse:grid hover:bg-background hover:text-foreground group-focus-within:grid group-hover:grid"><ExternalLink className="size-3.5" aria-hidden /></button>}
          {ref && props.onAddToChat && <button type="button" onClick={() => props.onAddToChat?.(ref)} aria-label={`Add ${att.filename} to chat`} title="Add to your message"
            className="hidden size-7 shrink-0 place-items-center rounded-md text-muted-foreground coarse:grid hover:bg-background hover:text-foreground group-focus-within:grid group-hover:grid"><Plus className="size-3.5" aria-hidden /></button>}
          {att.modifiedAt && <AuthenticatedDownload href={chatAttachmentHref(workspaceId, props.agentId ?? "", att.chatId, att.id, "original")} download={att.filename}
            aria-label={`Download the original upload of ${att.filename}`} title="Download the original upload"
            className="hidden size-7 shrink-0 place-items-center rounded-md text-muted-foreground coarse:grid hover:bg-background hover:text-foreground group-focus-within:grid group-hover:grid"><History className="size-3.5" aria-hidden /></AuthenticatedDownload>}
          <AuthenticatedDownload href={href} download={att.filename} ref={el => { if (el) attLinks.current.set(att.id, el); else attLinks.current.delete(att.id) }}
            aria-label={`Download ${att.filename}`} title={att.modifiedAt ? "Download the last saved version" : "Download"}
            className="mr-0.5 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground opacity-0 coarse:opacity-100 hover:bg-background focus-visible:opacity-100 group-focus-within:opacity-100 group-hover:opacity-100"><Download className="size-3.5" aria-hidden /></AuthenticatedDownload>
        </div>
      }
      if (entry.type === "group") {
        const open = openGroups.has(entry.key)
        const Icon = entry.icon
        return <div key={entry.key} data-group={entry.key} className="group flex items-center rounded-md hover:bg-accent">
          <button type="button" role="treeitem" aria-level={entry.depth + 1} aria-selected={false} aria-expanded={open} onClick={() => toggleGroup(entry.key)} title={entry.title} style={indent(entry.depth)}
            className="flex min-w-0 flex-1 items-center gap-1.5 py-1.5 pr-1 text-left text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring">
            {open ? <ChevronDown className="size-3 shrink-0 text-muted-foreground" aria-hidden /> : <ChevronRight className="size-3 shrink-0 text-muted-foreground" aria-hidden />}
            <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="truncate">{entry.label}</span>
            {entry.tag && <small className="shrink-0 rounded bg-muted px-1 text-micro text-muted-foreground">{entry.tag}</small>}
            {entry.pill && <small data-testid="crew-files-pill" className={cn("shrink-0 rounded px-1 text-micro", entry.pill.tone === "bad" ? "bg-destructive/10 text-destructive" : entry.pill.tone === "live" ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground")}>{entry.pill.label}</small>}
            {entry.count && <span className="ml-auto shrink-0 pl-2 text-micro tabular-nums text-muted-foreground">{entry.count}</span>}
          </button>
          {entry.full && props.onExpand && <button type="button" onClick={props.onExpand} aria-label={`Open ${entry.label} in the full explorer`} title="Open in Crews › Files"
            className="mr-0.5 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground opacity-0 coarse:opacity-100 hover:bg-background focus-visible:opacity-100 group-focus-within:opacity-100 group-hover:opacity-100"><ExternalLink className="size-3.5" aria-hidden /></button>}
        </div>
      }
      if (entry.type === "more") return props.onExpand && !props.page
        ? <button key={entry.key} type="button" onClick={props.onExpand} style={indent(entry.depth + 1)} className="flex items-center gap-1 py-1 text-xs text-muted-foreground hover:text-foreground hover:underline">{entry.text}<ChevronRight className="size-3" aria-hidden /></button>
        : <p key={entry.key} style={indent(entry.depth + 1)} className="py-1 text-xs text-muted-foreground">{entry.text.replace(/^Show all/, "More")}</p>
      if (entry.type === "note") return <p key={entry.key} role={entry.tone === "error" ? "alert" : entry.tone === "busy" ? "status" : undefined} style={indent(entry.depth + 1)}
        className={cn("flex items-center gap-1.5 py-1 pr-2 text-xs", entry.tone === "error" ? "text-destructive" : "text-muted-foreground")}>
        {entry.tone === "busy" && <Spinner className="size-3" />}{entry.text}
        {entry.tone === "error" && <button type="button" onClick={refresh} className="rounded border px-1.5 text-foreground hover:bg-accent">Try again</button>}</p>
      if (entry.type === "new-folder") return <div key={`new:${entry.parent}`} role="treeitem" aria-selected={false} data-testid="crew-files-new-folder" style={indent(entry.depth + 1)} className="flex items-start gap-2 rounded-md bg-accent py-1 pr-2">
        <Folder className="mt-1.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
        <NameEditor mode="create" label="Folder name" initial={entry.initial} taken={new Set((folders[entry.parent]?.items ?? []).map(i => i.name))}
          onCommit={name => createFolder(entry.parent, name)} onCancel={stopEditing} />
      </div>
      const { item, depth } = entry
      const open = item.is_dir && expanded.has(item.path)
      const Icon = item.is_dir ? (open ? FolderOpen : Folder) : fileKindIcon(item.name)
      if (editing?.kind === "rename" && editing.item.path === item.path) return <div key={item.path} role="treeitem" aria-selected={false} data-path={item.path} style={indent(depth + 1)} className="flex items-start gap-2 rounded-md bg-accent py-1 pr-2">
        <Icon className="mt-1.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
        <NameEditor mode="rename" label={`New name for ${item.name}`} initial={item.name} taken={new Set((folders[parentKey(item.path)]?.items ?? []).map(i => i.name))}
          onCommit={name => renameTo(item, name)} onCancel={stopEditing} />
      </div>
      return <div key={item.path} data-path={item.path}
        onDragOver={e => onDragOver(e, item.is_dir ? item.path : parentKey(item.path))} onDrop={e => onDrop(e, item.is_dir ? item.path : parentKey(item.path))}
        onContextMenu={e => { e.preventDefault(); setMore(null); setMenu({ item, x: e.clientX, y: e.clientY, opener: rowRefs.current.get(item.path) ?? null }) }}
        className={cn("group flex items-center rounded-md hover:bg-accent", selected === item.path && "bg-accent", item.is_dir && dropOn === item.path && "bg-primary/10 ring-1 ring-primary/50")}>
        <button type="button" role="treeitem" aria-level={depth + 1} aria-selected={selected === item.path} aria-expanded={item.is_dir ? open : undefined}
          tabIndex={item.path === tabStop ? 0 : -1} style={indent(depth)}
          ref={el => { if (el) rowRefs.current.set(item.path, el); else rowRefs.current.delete(item.path) }}
          onClick={() => activate(item)} onDoubleClick={() => { if (!item.is_dir) openFile(item) }} onFocus={() => setFocusPath(item.path)}
          className="flex min-w-0 flex-1 items-center gap-1.5 py-1.5 pr-1 text-left text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring">
          {item.is_dir ? (open ? <ChevronDown className="size-3 shrink-0 text-muted-foreground" aria-hidden /> : <ChevronRight className="size-3 shrink-0 text-muted-foreground" aria-hidden />) : <span className="w-3 shrink-0" aria-hidden />}
          <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
          <span className={cn("min-w-0 truncate", entry.version && "text-muted-foreground")}>{entry.version ?? item.name}</span>
          {newPaths.has(item.path) && <small className="shrink-0 rounded bg-primary/10 px-1 text-micro text-primary">New</small>}
          {item.pending && <small data-testid="crew-files-pending" title="Saved. The crew is idle, so the agent sees this file when the crew next starts." className="shrink-0 rounded bg-muted px-1 text-micro text-muted-foreground">Waiting for agent</small>}
          {entry.hint && <small className="truncate text-micro text-muted-foreground">in {entry.hint}</small>}
          {!item.is_dir && <span className="ml-auto shrink-0 pl-2 text-micro tabular-nums text-muted-foreground">
            {entry.when && <span data-testid="crew-files-when" className={cn(!entry.version && "hidden @[24rem]/files:inline")}>{entry.when} · </span>}{formatSize(item.size)}</span>}
        </button>
        {entry.versions && <button type="button" aria-expanded={openGroups.has(entry.versions.key)} onClick={() => toggleGroup(entry.versions!.key)}
          aria-label={`${entry.versions.count} versions of ${item.name}`} title={openGroups.has(entry.versions.key) ? "Hide older versions" : "Show older versions"}
          className="inline-flex h-6 shrink-0 items-center gap-0.5 rounded-md px-1 text-micro tabular-nums text-muted-foreground hover:bg-background hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring"><History className="size-3" aria-hidden />{entry.versions.count}</button>}
        {!item.is_dir && props.onAddToChat && has(item, "read") && <button type="button" onClick={() => { props.onAddToChat?.(fileRef(item)) }} aria-label={`Add ${item.name}${entry.version ? `, ${entry.version.toLowerCase()},` : ""} to chat`} title="Add to your message"
          className="hidden size-7 shrink-0 place-items-center rounded-md text-muted-foreground coarse:grid hover:bg-background hover:text-foreground group-focus-within:grid group-hover:grid"><Plus className="size-3.5" aria-hidden /></button>}
        <button type="button" aria-label={`More actions for ${item.name}${entry.version ? `, ${entry.version.toLowerCase()}` : ""}`} aria-haspopup="menu"
          onClick={e => { e.stopPropagation(); const r = e.currentTarget.getBoundingClientRect(); setMore(null); setMenu({ item, x: r.left, y: r.bottom, opener: e.currentTarget }) }}
          className="mr-0.5 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground opacity-0 coarse:opacity-100 hover:bg-background focus-visible:opacity-100 group-focus-within:opacity-100 group-hover:opacity-100"><MoreHorizontal className="size-3.5" aria-hidden /></button>
      </div>
  }
  // Each place is one closed card: its header, and everything under it indented on a guide line, so the
  // groups read as the place's children, never as more places beside it.
  const chunks: (typeof entries)[] = []
  for (const entry of entries) {
    if (entry.type === "section" || chunks.length === 0) chunks.push([entry])
    else chunks[chunks.length - 1].push(entry)
  }
  const tree = <div role="tree" aria-label="Files" onKeyDown={onTreeKey} data-testid="crew-files-list" className="@container/files space-y-2 pb-2">
    {chunks.map((chunk, i) => {
      const [head, ...rest] = chunk
      const isSection = head.type === "section"
      return <div key={isSection ? `card:${head.place.id}` : `card:${i}`} data-testid="crew-files-card" className="rounded-lg border bg-card p-1">
        {isSection ? renderEntry(head) : null}
        {(isSection ? rest : chunk).length > 0 && <div data-slot="crew-files-children" className={cn("space-y-px", isSection && "ml-[13px] mt-0.5 border-l border-border pl-1")}>
          {(isSection ? rest : chunk).map(renderEntry)}
        </div>}
      </div>
    })}
    {hits && rows.length === 0 && <p className="px-2 py-3 text-sm text-muted-foreground">Nothing matches “{query.trim()}”.</p>}
  </div>

  const peekItem = selectedRow && !selectedRow.item.is_dir ? selectedRow : null
  const peek = peekItem && <aside aria-label={`${peekItem.item.name} actions`} data-testid="crew-files-peek" className="rounded-md border bg-card p-2">
    <div className="flex items-start gap-2">
      {(() => { const Icon = fileKindIcon(peekItem.item.name); return <Icon className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden /> })()}
      <div className="min-w-0 flex-1">
        <p className="truncate text-sm font-medium">{peekItem.item.name}</p>
        <p className="truncate text-micro text-muted-foreground">{[formatSize(peekItem.item.size), formatWhen(peekItem.item.mod_time), `${label(peekItem.place)} · visible to ${peekItem.place.who}`].filter(Boolean).join(" · ")}</p>
      </div>
      <button type="button" onClick={() => { const key = peekItem.item.path; setSelected(null); rowRefs.current.get(key)?.focus() }} aria-label="Close" className="grid size-6 shrink-0 place-items-center rounded-md text-muted-foreground hover:bg-accent"><X className="size-3.5" aria-hidden /></button>
    </div>
    <div className="mt-2 flex flex-wrap items-center gap-1.5">
      {props.onAddToChat && has(peekItem.item, "read") && <button type="button" onClick={() => { props.onAddToChat?.(fileRef(peekItem.item)) }}
        className="inline-flex h-7 items-center gap-1 rounded-md bg-primary px-2 text-xs font-medium text-primary-foreground hover:bg-primary/90"><Plus className="size-3" aria-hidden />Add to chat</button>}
      {props.onPreviewFile && has(peekItem.item, "read") && <button type="button" onClick={() => openFile(peekItem.item)} className="inline-flex h-7 items-center gap-1 rounded-md border px-2 text-xs hover:bg-accent"><FolderOpen className="size-3" aria-hidden />Open</button>}
      {has(peekItem.item, "read") && <AuthenticatedDownload href={downloadHref(peekItem.item)} download={peekItem.item.name} className="inline-flex h-7 items-center gap-1 rounded-md border px-2 text-xs hover:bg-accent"><Download className="size-3" aria-hidden />Download</AuthenticatedDownload>}
      <button type="button" aria-label={`More actions for ${peekItem.item.name}`} aria-haspopup="menu"
        onClick={e => { e.stopPropagation(); const r = e.currentTarget.getBoundingClientRect(); setMore(null); setMenu({ item: peekItem.item, x: r.left, y: r.top - 300, opener: e.currentTarget }) }}
        className="grid size-7 place-items-center rounded-md border text-muted-foreground hover:bg-accent"><MoreHorizontal className="size-3.5" aria-hidden /></button>
    </div>
  </aside>

  const statusLine = <div role={status?.kind === "failed" ? "alert" : "status"} data-testid="crew-files-status" data-state={status?.kind ?? "idle"}
    className={cn("text-xs empty:hidden", status?.kind === "failed" ? "text-destructive" : "text-muted-foreground")}>
    {uploading || status?.kind === "busy" ? <p className="flex items-center gap-1.5"><Spinner className="size-3" />{status?.text ?? "Working…"}</p>
      : status ? <p className="flex items-start gap-1.5">{status.kind === "done" ? <Check className="mt-0.5 size-3 shrink-0 text-success" aria-hidden /> : status.kind === "failed" ? <AlertCircle className="mt-0.5 size-3 shrink-0" aria-hidden /> : <Upload className="mt-0.5 size-3 shrink-0" aria-hidden />}<span>{status.text}</span>
        {status.action && <button type="button" onClick={status.action.run} data-testid="crew-files-status-action" className="ml-1 rounded border px-1.5 text-foreground hover:bg-accent">{status.action.label}</button>}</p>
      : null}
  </div>

  const retry = failedFiles && !uploading && <button type="button" onClick={() => void runUpload(failedFiles.files, failedFiles.target, {})}
    className="inline-flex items-center gap-1 self-start rounded-md border px-2 py-0.5 text-xs hover:bg-accent">
    <RotateCcw className="size-3" aria-hidden />Retry {failedFiles.files.length === 1 ? failedFiles.files[0].name : `the ${failedFiles.files.length} that failed`}</button>

  const footer = <div className="flex items-center gap-3 border-t pt-1.5 text-xs">
    {/* In a chat its files are one folder; the raw records of each run are on the agent's Files page. */}
    {runsPlace && !props.chatId && <button type="button" onClick={() => setView("runs")} className="inline-flex items-center gap-1 text-muted-foreground hover:text-foreground hover:underline"><Lock className="size-3" aria-hidden />Run records</button>}
    <button type="button" onClick={() => setView("trash")} className="inline-flex items-center gap-1 text-muted-foreground hover:text-foreground hover:underline"><Trash2 className="size-3" aria-hidden />Trash</button>
  </div>

  const menuPlace = menu ? placeOf(places, menu.item.path) ?? sections[0] : null
  const homeRoot = sections.find(s => s.id === "home")?.root
  const sharedRoot = sections.find(s => s.id === "shared")?.root

  return <div className="relative flex h-full min-h-0 flex-col gap-2 p-2 text-sm" data-testid="crew-files" data-layout={props.page ? "page" : "narrow"} data-view="list"
    onDragOver={e => onDragOver(e, null)} onDragLeave={() => setDropOn(null)} onDrop={e => onDrop(e, null)}
    onClick={() => { if (menu) setMenu(null); if (more) setMore(null) }}>
    {toolbar}
    {dialog && <OpDialog dialog={dialog} close={() => setDialog(null)} workspaceId={workspaceId} crewId={crewId} folder={homeRoot ?? sharedRoot ?? ""} places={places}
      done={text => { say(text); setDialog(null); refresh() }} fail={fail} />}
    <div className="relative min-h-0 flex-1 overflow-auto">
      {tree}
      {dropOn && <div aria-hidden className="pointer-events-none sticky bottom-1 mx-auto w-fit rounded-md border border-primary/50 bg-background px-2 py-1 text-xs shadow-sm">
        Drop to upload to {targetLabel(dropOn)} · visible to {placeOf(sections, dropOn)?.who}</div>}
    </div>
    {peek}
    {statusLine}
    {retry}
    {footer}
    {menu && menuPlace && <ContextMenu menu={menu} place={menuPlace} props={{ ...props, layout: "narrow" }} close={() => { setMenu(null); menu.opener?.focus() }}
      actions={{
        open: () => { if (menu.item.is_dir) toggleFolder(menu.item.path, true); else openFile(menu.item) },
        addToChat: props.onAddToChat ? () => { props.onAddToChat?.(fileRef(menu.item)) } : undefined,
        newFolder: () => startNewFolder(menu.item.path),
        uploadHere: () => pick(menu.item.path),
        rename: () => setEditing({ kind: "rename", item: menu.item }),
        move: () => setDialog({ kind: "move", item: menu.item }),
        duplicate: () => void duplicate(menu.item),
        copyPath: () => { void navigator.clipboard?.writeText(crewContentPath(crewId, menu.item.path) ?? menu.item.path); say("Path copied.") },
        share: () => setDialog({ kind: "share", item: menu.item }),
        trash: () => void trashOne(menu.item),
        copyHome: homeRoot ? () => void copyTo(menu.item, homeRoot, sectionLabel(sections.find(s => s.id === "home")!, props.agentName)) : undefined,
        copyShared: () => { if (sharedRoot) void copyTo(menu.item, sharedRoot, "Crew shared") },
      }} />}
    {more && <MenuShell label="More file actions" x={more.x} y={more.y} close={() => setMore(null)} testId="crew-files-more-menu">
      {destinations.map(place => <MenuButton key={place.id} icon={FolderPlus} label={`New folder in ${label(place)}`} run={() => { setMore(null); startNewFolder(place.root) }} />)}
      <MenuButton icon={RefreshCw} label="Refresh" run={() => { setMore(null); refresh() }} separated={destinations.length > 0} />
      <MenuButton icon={showHidden ? Check : FileIcon} label={showHidden ? "Hide hidden files" : "Show hidden files"} run={() => { setMore(null); if (showHidden) setChatFiles({}); setShowHidden(v => !v) }} />
    </MenuShell>}
    {pending && <UploadDialog pending={pending} destinations={destinations} sections={sections} label={label} targetLabel={targetLabel}
      loading={!folders[pending.target] || (folders[pending.target].items === null && !folders[pending.target].error)}
      check={file => fileCheck(file, pending.target)} choices={choices}
      onChoice={(name, choice) => setChoices(c => ({ ...c, [name]: choice }))}
      onTarget={target => { setChoices({}); setPending(p => p && { ...p, target }) }}
      onRemove={file => setPending(p => { if (!p) return p; const files = p.files.filter(f => f !== file); return files.length ? { ...p, files } : null })}
      onCancel={() => setPending(null)}
      onUpload={files => void runUpload(files, pending.target, choices)} />}
  </div>
}

/**
 * Before anything is sent: where the files go, who will see them there, and
 * what happens to each one. A taken name keeps both unless the person picks
 * Replace; a file the server would refuse is said so here, not after.
 */
function UploadDialog({ pending, destinations, sections, label, targetLabel, loading, check, choices, onChoice, onTarget, onRemove, onCancel, onUpload }: {
  pending: Pending
  destinations: Place[]
  sections: Place[]
  label: (place: Place) => string
  targetLabel: (key: string) => string
  loading: boolean
  check: (file: File) => { state: "ready" | "script" | "taken" | "blocked"; text: string; item?: CrewFileItem }
  choices: Record<string, Choice>
  onChoice: (name: string, choice: Choice) => void
  onTarget: (key: string) => void
  onRemove: (file: File) => void
  onCancel: () => void
  onUpload: (files: File[]) => void
}) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => { ref.current?.querySelector<HTMLElement>("[data-autofocus]")?.focus() }, [])
  const section = placeOf(sections, pending.target)
  // A folder below a place's root is its own choice, listed first.
  const folderChoice = section && pending.target !== section.root ? pending.target : null
  const options: { key: string; title: string; who: string }[] = [
    ...(folderChoice && section ? [{ key: folderChoice, title: `${folderChoice.split("/").pop()} · folder in ${label(section)}`, who: section.who }] : []),
    ...destinations.map(place => ({ key: place.root, title: label(place), who: place.who })),
  ]
  const checked = pending.files.map(file => ({ file, ...check(file) }))
  const sending = checked.filter(c => c.state !== "blocked" && !(c.state === "taken" && (choices[c.file.name] ?? "keep") === "skip")).map(c => c.file)
  return <div ref={ref} role="dialog" aria-modal="true" aria-labelledby="crew-files-upload-title" data-testid="crew-files-upload"
    onClick={e => e.stopPropagation()} onKeyDown={e => { if (e.key === "Escape") { e.stopPropagation(); onCancel() } }}
    className="absolute inset-0 z-20 flex flex-col gap-3 overflow-auto bg-background p-3">
    <div className="flex items-center gap-2">
      <h3 id="crew-files-upload-title" className="flex-1 text-sm font-semibold">Upload {pending.files.length === 1 ? "1 file" : `${pending.files.length} files`}</h3>
      <button type="button" onClick={onCancel} aria-label="Cancel upload" className="grid size-7 place-items-center rounded-md text-muted-foreground hover:bg-accent"><X className="size-3.5" aria-hidden /></button>
    </div>
    <fieldset className="space-y-1">
      <legend className="mb-1 text-xs font-medium text-muted-foreground">Where, and who will see it</legend>
      {options.map((option, index) => <label key={option.key} className={cn("flex cursor-pointer items-start gap-2 rounded-md border p-2", pending.target === option.key && "border-primary bg-primary/5")}>
        <input type="radio" name="crew-files-upload-target" checked={pending.target === option.key} onChange={() => onTarget(option.key)} className="mt-0.5 size-3.5" {...(index === 0 ? { "data-autofocus": true } : {})} />
        <span className="min-w-0"><span className="block text-sm">{option.title}</span><span className="block text-micro text-muted-foreground">Visible to {option.who}</span></span>
      </label>)}
    </fieldset>
    <section aria-label="Files to upload" className="space-y-1">
      <h4 className="text-xs font-medium text-muted-foreground">Files</h4>
      {loading && <p role="status" className="flex items-center gap-1.5 text-xs text-muted-foreground"><Spinner className="size-3" />Checking names in {targetLabel(pending.target)}…</p>}
      <ul className="space-y-1">
        {checked.map(c => {
          const Icon = fileKindIcon(c.file.name)
          const choice = choices[c.file.name] ?? "keep"
          const canReplace = c.state === "taken" && !!c.item && !c.item.is_dir && !!c.item.etag && has(c.item, "write")
          return <li key={`${c.file.name}:${c.file.size}:${c.file.lastModified}`} className="rounded-md border p-2" data-state={c.state}>
            <div className="flex items-center gap-2">
              <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate text-sm">{c.file.name}</span>
              <span className="shrink-0 text-micro tabular-nums text-muted-foreground">{formatSize(c.file.size)}</span>
              <button type="button" onClick={() => onRemove(c.file)} aria-label={`Remove ${c.file.name}`} className="grid size-6 shrink-0 place-items-center rounded text-muted-foreground hover:bg-accent"><X className="size-3" aria-hidden /></button>
            </div>
            <p className={cn("mt-0.5 flex items-center gap-1 text-micro", c.state === "blocked" ? "text-destructive" : c.state === "taken" ? "text-foreground" : "text-muted-foreground")}>
              {c.state === "ready" && <Check className="size-3 text-success" aria-hidden />}{c.state === "blocked" && <AlertCircle className="size-3" aria-hidden />}{c.text}</p>
            {c.state === "taken" && <div role="radiogroup" aria-label={`${c.file.name} already exists`} className="mt-1 flex flex-wrap gap-1">
              {([["keep", "Keep both"], ["replace", "Replace"], ["skip", "Skip"]] as const).map(([value, text]) => <button key={value} type="button" role="radio" aria-checked={choice === value}
                disabled={value === "replace" && !canReplace} title={value === "replace" && !canReplace ? "Something other than a file you may change has this name" : undefined}
                onClick={() => onChoice(c.file.name, value)}
                className={cn("rounded-md border px-2 py-0.5 text-xs hover:bg-accent disabled:opacity-50", choice === value && "border-primary bg-primary/10")}>{text}</button>)}
            </div>}
          </li>
        })}
      </ul>
    </section>
    <p className="text-micro text-muted-foreground">Uploading stores the files. Nothing is run or opened by the upload itself.</p>
    <div className="mt-auto flex gap-1.5">
      <button type="button" onClick={() => onUpload(sending)} disabled={!sending.length || loading}
        className="inline-flex h-8 items-center gap-1.5 rounded-md bg-primary px-3 text-xs font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-50">
        <Upload className="size-3.5" aria-hidden />{sending.length ? `Upload ${sending.length === 1 ? "1 file" : `${sending.length} files`}` : "Nothing to upload"}</button>
      <button type="button" onClick={onCancel} className="h-8 rounded-md border px-3 text-xs hover:bg-accent">Cancel</button>
    </div>
  </div>
}
