"use client"
import { useLongWait } from "@/hooks/use-long-wait"

import { useEffect, useImperativeHandle, useRef, useState, type Ref } from "react"
import { ArrowLeft, Download, ExternalLink, History, Maximize2, Minimize2, Pencil, Share2 } from "lucide-react"

import { AgentActivityLine } from "@/components/features/pages/agent-activity-line"
import { Button } from "@/components/ui/button"
import { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { usePage } from "@/hooks/use-pages"
import { useSessionSafe } from "@/hooks/use-auth"
import { ArtifactNativeEditor } from "@/components/features/artifacts-library/native-editor"
import { nativeLeaveCloses, type NativeCraftHostStatus, type NativeLeave, type NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"
import { askEditorToLeave, keepTyping, mayHoldWork, saveUnknown, stillLeaving, TYPING_PAUSED, whileInSight } from "@/components/features/pages/ask-editor-to-leave"
import { DocumentArrived, DocumentPaused, useHandoverQuiet } from "@/components/features/pages/document-handover"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"
import { artifactsItemHref } from "@/components/features/chat/artifact-context/artifacts-href"
import { confirmLeaveUnsavedSheet, confirmShareUncalculated } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { useReportOpenDocument, versionNumber } from "@/components/features/chat/artifact-context/open-document"
import { useSheetPanel, type SheetPanelValue } from "@/components/features/chat/artifact-context/sheet/sheet-panel-context"
import { chatAttachmentHref, type ChatAttachment } from "@/lib/crew-files/origins"
import { announceChatAttachments } from "@/lib/crew-files/live-events"
import { chatCraftApp, craftAppReady, chatCraftFallbackReason, CHAT_DOCUMENT_WAITING, openChatDocument, shareChatDocument, type ChatCraftApp } from "@/lib/crew-files/chat-document"
import { craftActivitySaved, useCraftAgentLabel } from "@/lib/craft-agent-activity"
import { craftApp, isCraftFileApp } from "@/lib/mooring/craft-apps"
import { editorBrowserPreviewNotice } from "@/lib/mooring/editor-browser"
import { editorFrameSupported } from "@/components/features/pages/workbook-editor-host"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { shortFileName } from "@/lib/short-file-name"
import { ChatAttachmentPreview } from "./attachment-preview"
import { fileKindIcon } from "./file-kind"
import { hasReadableView, ReadableDocument } from "./readable-document"
import { useMayEdit } from "./use-may-edit"
import { CoverNotice, coverText, useReadCover } from "./use-read-cover"

/** What the person asked for waits this long for a workbook that is moving to the Sheet panel; then they decide. */
const MOVE_WAIT_MS = 12_000

/** A workbook on its way to the Sheet panel: the editor here is finishing. */
interface Move {
  /** What the person asked for meanwhile; the last one counts. */
  instead?: () => void
  timer?: ReturnType<typeof setTimeout>
  /** The person is being asked whether to leave without waiting; the end of the move waits for the answer. */
  asking?: boolean
  /** Whether the editor finished, once it answered. */
  finished?: boolean
  /** Aborted when what the person asked for is taken back: the move alone goes on. */
  room?: AbortSignal
}

type CloseRequest = {
  requestCloseRef?: Ref<() => void>
  /** Asked whether to leave without saving, the person chose to stay: whatever was to open instead is off, and the document has to be seen. */
  onStayed?: () => void
  /** The document began to close (it saves first), or it stays after all. Not called when it closes. The signal: this closing was taken back before it was done. */
  onLeaving?: (leaving: boolean) => AbortSignal | undefined
  /** The panel this lies in is closed, or shows another tab. */
  unseen?: boolean
  /** Brings it in sight, before a question about what is in it. */
  onReveal?: () => void
  /** Something was opened while this document closes, and takes its place once it is closed. */
  opensNext?: boolean
  /** What was to open next is off, the document only closes: Close was pressed again meanwhile, or (`late`) it waited too long. */
  onCancelNext?: (late?: boolean) => void
  /** Whether it closes for the Sheet under it to be seen, which the person was asked about and keeps. */
  toSheet?: () => boolean
}

type Props = CloseRequest & {
  /** True while a workbook only waits here, for its page or for the Sheet panel: nothing of it is open. */
  waitingRef?: Ref<boolean>
  att: ChatAttachment
  workspaceId: string
  agentId: string
  onClose: () => void
  /** The Sheet panel took the workbook over; the person did not close it. Default `onClose`. */
  onHandedOver?: () => void
  /** The editor wants the room of the whole row. */
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
  /** Where "Share as artifact" goes once the document is in Artifacts. */
  navigate?: (href: string) => void
}

/**
 * Where a workbook of this chat goes instead of an editor of its own (P2a). The person's own private chat with
 * the realtime Sheet on (`realtimeFiles`): the Sheet panel beside the chat, the realtime Sheet the composer uses,
 * so the agent can change it live. And in any chat, when that panel already holds this very Sheet: the panel
 * shows it, so a tab never runs two editors of one document. Null: Files keeps its own single-editor document.
 */
export function sheetPanelFor(panel: SheetPanelValue | null, app: ChatCraftApp | null, chatId: string, pageId: string | undefined): SheetPanelValue | null {
  if (!panel?.openFile || !pageId || app?.id !== "gridcraft") return null
  if (panel.mountedPageId === pageId) return panel
  return panel.realtimeFiles === true && panel.chatId === chatId ? panel : null
}

/** The Sheet it was to replace changed meanwhile, so the switch was called off. */
const NOT_OPENED = "This file didn’t open. Close it and open it again."
const ONLY_HERE = "Some changes are only in this browser. The document stays open."
/** The same when the browser refused a copy too: nothing brings the changes back once the editor is gone. */
const NOWHERE_ELSE = "Not saved, and this browser has no copy of your last changes. Leaving loses them. The document stays open."

/**
 * A chat file clicked in the chat's Files (owner decision 2026-12-16): it opens
 * in its Craft application, as the chat's own document — Sheet for a workbook,
 * Word for a .docx, PDF for a PDF, CAD for a drawing, FigCraft for a design, Presentation for a .pptx. The document belongs to the chat,
 * is seen by the chat's audience only and is not in Artifacts until "Share as
 * artifact". A PDF, a drawing, a design and a presentation show first to read, and Edit opens
 * the application (ReadableDocument). When the application is off, can't open that kind of file yet or
 * refuses, the read-only preview shows instead and one quiet line says why.
 * A PDF keeps the file viewer, which shows it fully, while PdfCraft isn't
 * turned on; its line says that editing is what is off. The rest have no
 * Craft application.
 */
export function ChatAttachmentOpen({ att, workspaceId, agentId, onClose, onHandedOver = onClose, waitingRef, unseen = false, onReveal, onStayed, onLeaving, opensNext, onCancelNext, toSheet, requestCloseRef, expanded = false, onExpandedChange, navigate = href => window.location.assign(href) }: Props) {
  const app = chatCraftApp(att.filename)
  const availability = useDocumentsAvailability(workspaceId)
  // Without the frame the Word and Sheet editors run in, nothing is opened: the preview and the download come at once.
  const noEditor = Boolean(app?.opens) && (app?.id === "wordcraft" || app?.id === "gridcraft") && !editorFrameSupported()
  const ready = app?.opens && !noEditor ? craftAppReady(app, availability) : false
  const [result, setResult] = useState<{ key: string; pageId?: string; reason?: string; retry?: true } | null>(null)
  /** The file that waits for the server to have room to open it. */
  const [waitingFor, setWaitingFor] = useState<string | null>(null)
  const [asked, setAsked] = useState(0)
  // It is asked for again only while the person has it in sight: nothing is made for a closed panel.
  const outOfSight = useRef(unseen)
  outOfSight.current = unseen
  const onceSeen = useRef<(() => void)[]>([])
  useEffect(() => { if (!unseen) for (const go of onceSeen.current.splice(0)) go() }, [unseen])
  const key = JSON.stringify([workspaceId, att.chatId, att.id])
  useEffect(() => {
    if (!app || !app.opens || ready !== true) return
    const controller = new AbortController()
    void openChatDocument({ workspaceId, agentId, chatId: att.chatId, attachmentId: att.id, signal: controller.signal,
      onWaiting: () => { if (!controller.signal.aborted) setWaitingFor(key) }, inSight: async () => { if (outOfSight.current) await new Promise<void>(go => onceSeen.current.push(go)) } })
      .then(r => { if (!controller.signal.aborted) setResult("pageId" in r ? { key, pageId: r.pageId } : { key, reason: r.reason, retry: r.retry }) })
      .catch(() => { if (!controller.signal.aborted) setResult({ key, reason: "The document couldn’t be opened — showing a preview" }) })
      .finally(() => { if (!controller.signal.aborted) setWaitingFor(null) })
    return () => { controller.abort(); setWaitingFor(null) }
  }, [key, ready, asked]) // eslint-disable-line react-hooks/exhaustive-deps -- once per file and answer
  const current = result?.key === key ? result : null
  // P2a: the workbook goes to the Sheet panel beside the chat (one editor per document in this tab); Files closes.
  const panel = useSheetPanel()
  const remember = panel?.chatId === att.chatId ? panel.rememberAttachment : undefined
  useEffect(() => {
    if (current?.pageId) remember?.(att.id, current.pageId)
  }, [att.id, current?.pageId, remember])
  // The panel may become available only later (a wider window, the right to write came back). By then the workbook
  // has an editor here, maybe with unsaved work: it goes over only once that editor has finished (`onPanelReady`).
  const quiet = useHandoverQuiet(true)
  const target = sheetPanelFor(panel, app, att.chatId, current?.pageId)
  const [here, setHere] = useState<string | null>(null)
  const openHere = Boolean(current?.pageId) && (!target || here === key)
  const handTo = openHere ? null : target
  // Also in a window too narrow for the Sheet panel: it may be wide again by the time the page comes.
  const waits = Boolean(handTo) || !current && ready !== false && !noEditor && app?.id === "gridcraft"
  useImperativeHandle(waitingRef, () => waits, [waits])
  const handed = useRef<string | null>(null)
  // While the Sheet under it is being left, this says that nothing can be typed, not that the file is opening: the person
  // may keep that Sheet. `ended`: it was not asked to open after all, and nothing else took its place here.
  const [behind, setBehind] = useState<{ key: string; ended?: true } | null>(null)
  useEffect(() => { if (openHere) { setHere(key); handed.current = null } }, [openHere, key])
  // Nothing moves to the Sheet panel until this one is in sight again: it could ask about a Sheet nobody sees.
  useEffect(() => {
    if (unseen || !handTo?.openFile || !current?.pageId || handed.current === key) return
    handed.current = key
    const pending = handTo.openFile(current.pageId, { chatId: att.chatId, attachmentId: att.id, filename: att.filename, agentId, edited: Boolean(att.modifiedAt) })
    if (pending) {
      setBehind({ key })
      void pending.then(result => { if (result === "close") onHandedOver(); else setBehind(now => now?.key === key ? { key, ended: true } : now) })
    }
    else onHandedOver()
  }, [handTo, current?.pageId, key, unseen]) // eslint-disable-line react-hooks/exhaustive-deps -- once per file

  if (!app) return <><DocumentArrived /><ChatAttachmentPreview att={att} workspaceId={workspaceId} agentId={agentId} onClose={onClose} /></>
  const fallback = (reason: string, onRetry?: () => void) => <><DocumentArrived /><ChatAttachmentPreview att={att} workspaceId={workspaceId} agentId={agentId} onClose={onClose} notice={reason} onRetry={onRetry} expanded={expanded} onExpandedChange={onExpandedChange} /></>
  if (!app.opens) return fallback(chatCraftFallbackReason(app, att.filename))
  if (noEditor) return fallback(editorBrowserPreviewNotice(app.label))
  // Availability decides what a file opens in. It never takes away a document that is already open, with what is
  // unsaved in it: a check that failed says nothing, and an open editor asks about its own access.
  if (!current?.pageId) {
    if (ready === false && app.id === "pdfcraft" && !availability.isError) return fallback("PDF editing isn’t turned on — showing a read-only preview")
    // On, but its package is missing or cannot run.
    if (ready === false && !availability.isError && isCraftFileApp(app.id) && availability.applications?.[app.id] === "open") return fallback(`${app.label} isn’t available on this server — showing a preview`)
    if (ready === false) return fallback(availability.isError ? `${app.label} couldn’t be confirmed — showing a preview` : `${app.label} isn’t turned on — showing a preview`)
  }
  // The file can be read meanwhile.
  if (!current && waitingFor === key) return fallback(CHAT_DOCUMENT_WAITING)
  if (current?.reason) return fallback(current.reason, current.retry ? () => { setResult(null); setAsked(n => n + 1) } : undefined)
  if (handTo) return <div className="flex items-center gap-2 p-4">
    <Button type="button" variant="ghost" size="icon" aria-label="Close document" onClick={onClose} className="size-8 shrink-0 coarse:size-[44px]"><ArrowLeft className="size-4" aria-hidden /></Button>
    {behind?.key === key
      ? <p role="status" aria-live={quiet && !behind.ended ? "off" : undefined} data-testid="chat-attachment-opening" className="text-sm text-muted-foreground">{behind.ended && <DocumentArrived />}{behind.ended ? NOT_OPENED : TYPING_PAUSED}</p>
      : <OpeningLabel label={app.label} className="text-sm text-muted-foreground" />}
  </div>
  return <ChatCraftDocument requestCloseRef={requestCloseRef} unseen={unseen} onReveal={onReveal} onStayed={onStayed} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} toSheet={toSheet} att={att} name={att.filename} chatId={att.chatId} app={app} workspaceId={workspaceId} agentId={agentId} pageId={current?.pageId} onClose={onClose}
    onPanelReady={target && openHere && !unseen ? () => setHere(null) : undefined} expanded={expanded} onExpandedChange={onExpandedChange} navigate={navigate} />
}

/**
 * A document the agent made or changed in this chat, beside the chat: the same editor and leave routine as a
 * chat file's document. It has no chat file behind it, so it links to its place in Artifacts instead.
 */
export function ChatPageDocument({ pageId, chatId, workspaceId, agentId, onClose, unseen, onReveal, onStayed, onLeaving, opensNext, onCancelNext, toSheet, requestCloseRef, expanded = false, onExpandedChange }: CloseRequest & Pick<Props, "expanded" | "onExpandedChange"> & { pageId: string; chatId: string; workspaceId: string; agentId: string; onClose: () => void }) {
  const { page, loading, notFound } = usePage(workspaceId, `@${pageId}`)
  const opening = loading && !notFound
  const showOpening = useLongWait(opening)
  const quiet = useHandoverQuiet()
  const human = useSessionSafe().data?.user?.id
  const key = JSON.stringify([human, workspaceId, pageId])
  // An editor that has opened stays when the page is asked about again and refused, also by a sign-in that is only
  // renewed: it checks its own access, hides what may no longer be read and says what became of the unsaved text. This
  // keeps only the name it opened with, for the same person; nothing is read on its behalf.
  const [openedKey, setOpenedKey] = useState<string>()
  const last = useRef<{ key: string; page: NonNullable<typeof page> }>(undefined)
  if (page) last.current = { key, page }
  const shown = page ?? (openedKey === key && last.current?.key === key ? last.current.page : null)
  const app = craftApp(shown?.nativeCraftApplication)
  if (!shown || !app) return <div className="flex min-h-0 flex-1 flex-col bg-background">
    <header className="flex h-12 shrink-0 items-center border-b px-2">
      <Button type="button" variant="ghost" size="icon" aria-label="Close document" onClick={onClose} className="size-8 shrink-0 coarse:size-[44px]"><ArrowLeft className="size-4" aria-hidden /></Button>
    </header>
    {!opening && <DocumentArrived />}
    <p role="status" aria-live={quiet && opening ? "off" : undefined} className={opening && !showOpening ? "sr-only" : "p-4 text-sm text-muted-foreground"}>{opening ? "Opening…" : "This document is not available."}</p>
  </div>
  return <ChatCraftDocument requestCloseRef={requestCloseRef} unseen={unseen} onReveal={onReveal} onStayed={onStayed} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} toSheet={toSheet} onOpened={() => setOpenedKey(key)} name={shown.name || shown.slug || app.label} called={shown.name || shown.slug || undefined} chatId={chatId} app={{ id: app.id, label: app.label }} workspaceId={workspaceId} agentId={agentId}
    pageId={pageId} onClose={onClose} expanded={expanded} onExpandedChange={onExpandedChange} navigate={href => window.location.assign(href)} />
}

function ChatCraftDocument({ att, name, called = att?.filename, onOpened, chatId, app, workspaceId, agentId, pageId, onClose, onPanelReady, unseen = false, onReveal, onStayed, onLeaving, opensNext = false, onCancelNext, toSheet, requestCloseRef, expanded, onExpandedChange, navigate }: CloseRequest & {
  /** The chat file behind the document; absent for a document the agent made. */
  att?: ChatAttachment; name: string; chatId: string
  /** Its own name, for a question about it: the application's, which the heading falls back to, names no document. */
  called?: string
  /** The editor has opened, so there may be work in it. Not while the document is only read. */
  onOpened?: () => void
  app: { id: string; label: string }; workspaceId: string; agentId: string; pageId?: string; onClose: () => void
  /** The Sheet panel can take this workbook over now; called once the editor here has finished. */
  onPanelReady?: () => void
  expanded: boolean; onExpandedChange?: (expanded: boolean) => void; navigate: (href: string) => void
}) {
  const format = att ? fileFormat(att.filename) : app.id === "wordcraft" ? "docx" : craftApp(app.id)?.files[0]?.extension
  const Icon = fileKindIcon(att ? name : `document.${format}`)
  const [status, setStatus] = useState<NativeCraftHostStatus>()
  // The document to read, until the person asks for the editor or there is nothing to read.
  const [reading, setReading] = useState(() => hasReadableView(app.id))
  const [readVersion, setReadVersion] = useState<string>()
  // After Edit the document that was read stays over the editor until that has drawn it.
  const cover = useReadCover(status, readVersion)
  const { covering } = cover
  const coverNotice = covering && (cover.waits !== undefined || cover.stuck)
  const readerShown = reading || covering
  // The line over the panel says for both documents that the next one is opening.
  const quiet = useHandoverQuiet()
  /** No editor comes: what is shown in its place says why, or shows the document. */
  const [withoutEditor, setWithoutEditor] = useState(false)
  const paused = Boolean(status?.typingPaused) && !status?.offlineText
  const arrived = pageId && (readerShown ? readVersion !== undefined : withoutEditor || status && (status.ready || !status.opening) && !paused)
  const editorOpen = Boolean(pageId && !readerShown && status?.ready)
  useEffect(() => { if (editorOpen) onOpened?.() }, [editorOpen]) // eslint-disable-line react-hooks/exhaustive-deps -- once it opens
  // A person who may edit sees what the agent does while reading too; a reader sees only the version. An open editor says it itself.
  const [agentSaved, setAgentSaved] = useState<{ version: string; text?: string }>()
  useEffect(() => pageId && reading ? subscribeAgentVersions(pageId, event => setAgentSaved({ version: event.version, text: event.craft && craftActivitySaved(event.craft) })) : undefined, [pageId, reading])
  const onItsWay = agentSaved && (versionNumber(readVersion) ?? 0) < Number(agentSaved.version) ? agentSaved.text : undefined
  const agentWorks = useCraftAgentLabel(pageId ?? "", pageId && reading ? app.id : undefined, reading ? onItsWay : undefined, workspaceId)
  const mayEdit = useMayEdit(workspaceId, pageId, Boolean(agentWorks))
  const agentLabel = mayEdit ? agentWorks : undefined
  const stopReading = () => { setReading(false); cover.end() }
  const [sharing, setSharing] = useState(false)
  const [message, setMessage] = useState<string | null>(null)
  const dirty = Boolean(status?.dirty)
  // P1b: the document this chat's next message is sent beside — the file at once, its page and version once the
  // editor shows them. A claim the server checks; it never lets the agent change the document.
  useReportOpenDocument(chatId, { attachment_id: att?.id, page_id: pageId, version: readerShown ? versionNumber(readVersion) : status?.ready ? versionNumber(status.version) : undefined,
    format, view: status?.ready && status.editing ? "editing" : "viewing" }, name)
  // What the leave question calls it without a name: "Leave this Sheet?", otherwise "Leave this document?".
  const what = app.id === "gridcraft" ? "Sheet" : "document"
  // The editor's own leave routine, the same for every Craft editor: Sheet and Word finish the save, wait for the
  // server to confirm it and only then give the lease back; PDF, CAD and FigCraft can't be asked to save, so changes
  // not saved in the app keep them open. Each says what leaving came to.
  const leaveRef = useRef<NativeLeave | null>(null)
  const [leaving, setLeaving] = useState(false)
  // Why Back kept the editor open, with Try again; cleared by the next Back, or once the editor reports a newly
  // confirmed save with nothing unsaved (the notice would otherwise contradict the bar's "Saved").
  const [kept, setKept] = useState<string | null>(null)
  const savedVersion = status?.savedVersion
  const clean = Boolean(status && !status.dirty && status.phase === "saved")
  useEffect(() => { if (savedVersion && clean) setKept(null) }, [savedVersion, clean])
  // A version saved here, before the attachment list caught up: the original upload is then a separate download.
  const [savedHere, setSavedHere] = useState(false)
  const edited = Boolean(att?.modifiedAt) || savedHere
  // While the workbook moves to the Sheet panel by itself: what the person asked for meanwhile goes first.
  const moving = useRef<Move | null>(null)
  // The editor that finished for a move that did not happen can't be written in any more: a fresh one takes its place.
  const [opening, setOpening] = useState(0)
  // Close runs once. What opens after it is the caller's; pressing Close again takes only that back.
  const ending = useRef<object | null>(null)
  const finish = () => { ending.current = null; onClose() }
  const stays = () => { ending.current = null; onLeaving?.(false) }
  const outOfSight = useRef(unseen)
  outOfSight.current = unseen
  // Never asked about a document that is not in sight: it is shown first. The question says its name in any case: the
  // panel may be closed under it.
  const beforeAsking = () => {
    if (outOfSight.current) onReveal?.()
    return shortFileName(called) ? { leaves: called } : undefined
  }
  // Without a name to say, the document stays in sight for as long as it is asked about.
  const asked = useRef(new Set<AbortSignal>())
  const reveal = useRef(onReveal)
  reveal.current = onReveal
  useEffect(() => { if (unseen && !shortFileName(called) && Array.from(asked.current).some(question => !question.aborted)) reveal.current?.() }, [unseen, called])
  // A question about this document never outlives it.
  const gone = useRef<AbortController | null>(null)
  useEffect(() => { const here = gone.current = new AbortController(); return () => here.abort() }, [])
  /**
   * The one way to ask here. The question belongs to the closing it is asked for (`room`) and to this document, and is
   * withdrawn with either: null then, whatever is answered late. `away`: for a link or Back, which returns to no Sheet.
   */
  const askToLeave = async (unknown: boolean, room?: AbortSignal, away = false): Promise<boolean | null> => {
    const ends = [gone.current?.signal, room].filter(signal => signal !== undefined)
    if (ends.some(signal => signal.aborted)) return null
    const question = new AbortController(), end = () => question.abort()
    for (const signal of ends) signal.addEventListener("abort", end)
    try {
      const shown = beforeAsking()
      asked.current.add(question.signal)
      const names = !away && toSheet?.() ? { leaves: called, returning: app.id === "gridcraft" ? "To return to the other Sheet, close this one first." : `To return to the Sheet, close this ${app.id === "wordcraft" ? "Word " : ""}document first.` } : shown
      const leaves = await confirmLeaveUnsavedSheet(what, unknown, question.signal, names).catch(() => false)
      return question.signal.aborted ? null : leaves
    } finally {
      asked.current.delete(question.signal)
      for (const signal of ends) signal.removeEventListener("abort", end)
    }
  }
  const latestStatus = useRef(status)
  latestStatus.current = status
  const pressBack = () => { if (opensNext && (ending.current || moving.current?.instead)) onCancelNext?.(); void back() }
  const back = async () => {
    const move = moving.current
    if (move) {
      move.instead = onClose
      const room = move.room = onLeaving?.(true) ?? undefined
      // Taken back: only the move goes on, and ends by whether this is in sight then.
      room?.addEventListener("abort", () => {
        if (moving.current !== move || move.room !== room) return
        clearTimeout(move.timer)
        move.timer = move.instead = move.room = undefined
        setKept(null)
        endMove(move)
      })
      if (!move.asking) move.timer ??= setTimeout(() => void leaveMove(move), MOVE_WAIT_MS)
      return
    }
    if (ending.current) return
    setKept(null)
    const leave = leaveRef.current
    if (!leave) {
      if (!dirty) { onClose(); return }
      const own = ending.current = {}, room = onLeaving?.(true) ?? undefined
      room?.addEventListener("abort", () => { if (ending.current === own) ending.current = null })
      const leaves = await askToLeave(saveUnknown(null, undefined, status), room)
      if (room?.aborted) return
      if (leaves) finish()
      else { stays(); if (leaves === false) onStayed?.() }
      return
    }
    // `room`: this closing, until it is taken back.
    const own = ending.current = {}, room = onLeaving?.(true) ?? undefined
    // At once, not when the save ends: what is opened next presses Close again.
    room?.addEventListener("abort", () => { if (ending.current === own) { ending.current = null; setLeaving(false) } })
    setLeaving(true)
    // A save that never ends keeps nobody in: the editor is told that the person stays, gives the keyboard back at once,
    // and its late answer closes nothing.
    const answer = await askEditorToLeave(leave, () => latestStatus.current, left => !left || !nativeLeaveCloses(left), leave, room)
    if (room?.aborted) return
    setLeaving(false)
    if (answer === "kept") { finish(); return }
    const timedOut = answer === "late"
    // What waited to open was asked for a while ago: it no longer comes on its own.
    if (timedOut) onCancelNext?.(true)
    const unknown = saveUnknown(leave, answer, latestStatus.current)
    // Busy with a save that was given up on, by whichever way out: that alone keeps nobody in.
    const stuck = !timedOut && answer?.state === "busy" && stillLeaving(leave)
    const outcome: NativeLeaveOutcome = timedOut || stuck || !answer && unknown ? { state: "unsaved", reason: "save-unconfirmed" } : answer || { state: "unsaved", reason: "local-only" }
    // Saved and released, or saved with the release left to a keepalive and the lease's expiry: close.
    if (nativeLeaveCloses(outcome)) { finish(); return }
    if (outcome.state === "busy") { stays(); setKept("Still finishing a change. The document stays open."); return }
    // Real unsaved work: the save was not confirmed, or a change exists only in this browser. The editor stays
    // with its local draft and the save state; leaving anyway is the person's explicit choice.
    setKept(outcome.reason === "save-unconfirmed" ? "Your last changes are not confirmed as saved. The document stays open."
      : outcome.reason === "save-refused" ? "Not saved: the editor can’t save your last change, as its notice says. Leaving loses it. The document stays open."
      : outcome.reason === "not-saved-in-app" ? `Your changes are not saved yet. Save in ${app.label} to keep them, or leave without saving. The document stays open.`
      : ONLY_HERE)
    const leaves = await askToLeave(unknown, room)
    if (room?.aborted) return
    if (leaves === null) { stays(); return }
    if (leaves) { setKept(null); finish() } else { stays(); onStayed?.(); keepTyping(whileInSight(leaveRef.current?.focusEditor, () => !outOfSight.current)) }
  }
  // Nobody asked for this move, so it never asks and never costs anything: a workbook with unsaved changes, or one the
  // editor can't finish with, stays here until it is opened again.
  const panelReady = useRef(onPanelReady)
  panelReady.current = onPanelReady
  const panelWaits = Boolean(onPanelReady)
  const backNow = useRef(back)
  backNow.current = back
  // Ends by what holds now, not by what held when the move began: the window may be narrow again.
  const endMove = (move: Move) => {
    if (moving.current !== move || move.finished === undefined || move.asking) return
    clearTimeout(move.timer)
    moving.current = null
    setKept(null)
    if (move.instead) { if (move.finished) move.instead(); else void backNow.current() }
    else if (!move.finished) return
    else if (panelReady.current) panelReady.current()
    else { setStatus(undefined); setOpening(n => n + 1) }
  }
  // The editor did not finish in time: leaving without it is the person's explicit choice.
  const leaveMove = async (move: Move) => {
    move.timer = undefined
    move.asking = true
    const room = move.room
    setKept("Still finishing a change. The document stays open.")
    // It ran out of time, so how its save ends is not known.
    const leave = await askToLeave(true, room)
    move.asking = false
    if (moving.current !== move) return
    if (leave === null) { endMove(move); return }
    if (leave) { moving.current = null; setKept(null); move.instead?.(); return }
    move.instead = move.room = undefined
    onLeaving?.(false)
    onStayed?.()
    keepTyping(whileInSight(leaveRef.current?.focusEditor, () => !outOfSight.current))
    endMove(move)
  }
  useEffect(() => () => { clearTimeout(moving.current?.timer); moving.current = null }, [])
  useEffect(() => {
    // One move at a time: the one under way ends by the width at its end.
    if (!panelWaits || dirty || leaving || moving.current) return
    const leave = leaveRef.current
    if (!leave) { panelReady.current?.(); return }
    const move: Move = moving.current = {}
    void leave().then(nativeLeaveCloses, () => false).then(finished => { move.finished = finished; endMove(move) })
  }, [panelWaits]) // eslint-disable-line react-hooks/exhaustive-deps -- once, as the panel becomes available
  // A refused switch must not run when the user closes the document later.
  useImperativeHandle(requestCloseRef, () => () => { void back() })
  const share = async () => {
    if (!pageId || !att) return
    setSharing(true); setMessage(null)
    try {
      const shared = await shareChatDocument({ workspaceId, agentId, chatId, attachmentId: att.id, confirm: confirmShareUncalculated })
      if ("pageId" in shared) navigate(artifactsItemHref(workspaceId, shared.pageId))
      else setMessage(shared.error || null)
    } finally { setSharing(false) }
  }
  return <section aria-label={`${name} in ${app.label}`} data-testid="chat-attachment-craft" data-dirty={dirty ? "true" : "false"} data-holds-work={mayHoldWork(status) ? "true" : "false"} data-app={app.id} data-page={pageId ?? ""}
    data-view={reading ? "reading" : "editor"} data-version={readerShown ? readVersion ?? "" : status?.ready ? status.version ?? "" : ""} data-editing={status?.ready && status.editing ? "true" : "false"}
    className="flex min-h-0 flex-1 flex-col bg-background">
    {arrived && <DocumentArrived />}{paused && <DocumentPaused />}
    <header className="flex h-12 shrink-0 items-center gap-1.5 border-b px-2">
      <Button type="button" variant="ghost" size="icon" aria-label={att ? "Back to files" : "Close document"} aria-busy={leaving} disabled={leaving && !opensNext} onClick={pressBack} className="size-8 shrink-0 coarse:size-[44px]">
        <ArrowLeft className="size-4" aria-hidden />
      </Button>
      <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      <h2 className="min-w-0 flex-1 truncate text-sm font-semibold" title={name}>{name}</h2>
      {leaving && opensNext && <span role="status" aria-live={quiet ? "off" : undefined} className="shrink-0 text-xs text-muted-foreground">Opening…</span>}
      <span data-testid="chat-attachment-app" className="shrink-0 rounded-full border px-2 py-0.5 text-xs text-muted-foreground max-md:hidden">{app.label}</span>
      {reading && pageId && <Button type="button" size="sm" variant="outline" onClick={() => { setReading(false); if (readVersion) cover.start() }} className="coarse:min-h-[44px]"><Pencil className="size-3.5" aria-hidden />Edit</Button>}
      {!att && pageId && <Button asChild size="sm" variant="ghost" className="coarse:min-h-[44px]"><a href={artifactsItemHref(workspaceId, pageId)}><ExternalLink className="size-3.5" aria-hidden />Open in Artifacts</a></Button>}
      {att && <Button type="button" size="sm" variant="ghost" disabled={!pageId || sharing} onClick={() => void share()} className="shrink-0 coarse:min-h-[44px] coarse:min-w-[44px]"
        title="Puts this document into Artifacts, where it can be shared with the crew. Until then it stays in this chat.">
        <Share2 className="size-3.5" aria-hidden /><span className="max-md:sr-only">Share as artifact</span>
      </Button>}
      {att && edited && <Button asChild size="icon" variant="ghost" className="size-8 coarse:size-[44px]">
        <AuthenticatedDownload href={chatAttachmentHref(workspaceId, agentId, att.chatId, att.id, "original")} download={att.filename}
          aria-label={`Download the original upload of ${att.filename}`} title="Download the original upload">
          <History className="size-4" aria-hidden />
        </AuthenticatedDownload>
      </Button>}
      {/* The last saved version in the file's own format (a Word document exported as .docx); the upload until a save. */}
      {att && <Button asChild size="icon" variant="ghost" className="size-8 coarse:size-[44px]">
        <AuthenticatedDownload href={chatAttachmentHref(workspaceId, agentId, att.chatId, att.id)} download={att.filename} aria-label={`Download ${att.filename}`} title="Download the last saved version">
          <Download className="size-4" aria-hidden />
        </AuthenticatedDownload>
      </Button>}
      {onExpandedChange && <Button type="button" variant="ghost" size="icon" aria-pressed={expanded} aria-label={expanded ? "Show chat alongside" : "Expand"} onClick={() => onExpandedChange(!expanded)} className="size-8 coarse:size-[44px]">
        {expanded ? <Minimize2 className="size-4" aria-hidden /> : <Maximize2 className="size-4" aria-hidden />}
      </Button>}
    </header>
    {message && <p role="alert" className="border-b px-3 py-2 text-xs text-muted-foreground">{message}</p>}
    {/* The editor's own notice says the same, with its own Try again: one of each is enough. */}
    {kept && !status?.offersRetry && <div role="status" data-testid="chat-attachment-kept" className="flex flex-wrap items-center gap-2 border-b px-3 py-1.5 text-xs text-muted-foreground">
      <span className="min-w-0 flex-1">{kept === ONLY_HERE && (status?.notKept || status?.noCopy) ? NOWHERE_ELSE : kept}</span>
      <Button type="button" size="xs" variant="outline" disabled={leaving} onClick={() => void back()} className="coarse:min-h-[44px]">Try again</Button>
    </div>}
    {readerShown && pageId && <div role="group" aria-label="Document activity" className={coverNotice ? "min-h-7 shrink-0 px-3 py-1" : "h-7 shrink-0 truncate px-3 py-1"}>
      {coverNotice ? <CoverNotice cover={cover} application={app.id} label={app.label} /> : <AgentActivityLine key={pageId} text={covering ? coverText(cover, app.label, status)
        : agentLabel ?? (versionNumber(readVersion) ? `Showing version ${readVersion}` : undefined)} />}
    </div>}
    <div className="relative flex min-h-0 min-w-0 flex-1 flex-col">
      {pageId && readerShown && <div className={covering ? "absolute inset-0 z-20 flex flex-col overflow-auto bg-background" : "flex min-h-0 flex-1 flex-col overflow-auto"}>
        <ReadableDocument key={pageId} workspaceId={workspaceId} pageId={pageId} applicationId={app.id} name={name} onVersion={setReadVersion} onUnavailable={stopReading} />
      </div>}
      {/* Under the cover nothing of the editor is seen, so the keyboard and a screen reader don't reach it either. */}
      {!(pageId && reading) && <div inert={covering} aria-hidden={covering || undefined} data-testid="chat-attachment-editor" className="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto">
        {pageId
          ? <ArtifactNativeEditor key={opening} workspaceId={workspaceId} pageId={pageId} fileName={att && isCraftFileApp(app.id) ? att.filename : undefined} fallback={null} openingText={!quiet} onStatus={setStatus} leaveRef={leaveRef} onStayed={onStayed} onAsk={unconfirmed => askToLeave(unconfirmed, undefined, true)}
              onAvailability={(answer, wait) => { setWithoutEditor(answer !== "loading" && answer !== "enabled"); cover.onAvailability(answer, wait) }}
              onSaved={version => { if (version !== "1") setSavedHere(true); cover.onSaved(version); if (att) announceChatAttachments(chatId) }} />
          : <OpeningLabel label={app.label} className="p-4 text-sm text-muted-foreground" />}
      </div>}
    </div>
  </section>
}

/** The file name's extension in lower case, the open document's format hint. */
function fileFormat(name: string): string | undefined {
  const dot = name.lastIndexOf(".")
  return dot > 0 ? name.slice(dot + 1).toLowerCase() : undefined
}

function OpeningLabel({ label, className }: { label: string; className: string }) {
  const visible = useLongWait(true)
  const quiet = useHandoverQuiet()
  return <p role="status" aria-live={quiet ? "off" : undefined} data-testid="chat-attachment-opening" className={visible ? className : "sr-only"}>Opening in {label}…</p>
}
