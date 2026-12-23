"use client"

import { useEffect, useRef, useState } from "react"
import { ArrowLeft, Download, History, Maximize2, Minimize2, Share2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { ArtifactNativeEditor } from "@/components/features/artifacts-library/native-editor"
import { nativeLeaveCloses, type NativeCraftHostStatus, type NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"
import { artifactsItemHref } from "@/components/features/chat/artifact-context/artifacts-href"
import { confirmLeaveUnsavedSheet, confirmShareUncalculated } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { useReportOpenDocument, versionNumber } from "@/components/features/chat/artifact-context/open-document"
import { useSheetPanel, type SheetPanelValue } from "@/components/features/chat/artifact-context/sheet/sheet-panel-context"
import { chatAttachmentHref, type ChatAttachment } from "@/lib/crew-files/origins"
import { announceChatAttachments } from "@/lib/crew-files/live-events"
import { chatCraftApp, chatCraftFallbackReason, openChatDocument, shareChatDocument, type ChatCraftApp } from "@/lib/crew-files/chat-document"
import { ChatAttachmentPreview } from "./attachment-preview"
import { fileKindIcon } from "./file-kind"

type Props = {
  att: ChatAttachment
  workspaceId: string
  agentId: string
  onClose: () => void
  /** The editor wants the room of the whole row. */
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
  /** Where "Share as artifact" goes once the document is in Artifacts. */
  navigate?: (href: string) => void
}

/** Whether this person's Craft application for the file is turned on and ready, as far as the page can tell before asking. */
function appReady(app: ChatCraftApp, availability: ReturnType<typeof useDocumentsAvailability>): boolean | undefined {
  if (availability.isLoading) return undefined
  if (availability.isError) return false
  if (app.id === "gridcraft") return availability.gridcraftWorkbook
  if (app.id === "wordcraft") return availability.wordcraftNative
  return availability.craftFiles[app.id] === true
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

/**
 * A chat file clicked in the chat's Files (owner decision 2026-12-16): it opens
 * in its Craft application, as the chat's own document — Sheet for a workbook,
 * Word for a .docx, PDF for a PDF, CAD for a drawing, FigCraft for a design. The document belongs to the chat,
 * is seen by the chat's audience only and is not in Artifacts until "Share as
 * artifact". When the application is off, can't open that kind of file yet or
 * refuses, the read-only preview shows instead and one quiet line says why.
 * A PDF keeps the file viewer, which shows it fully, while PdfCraft isn't
 * turned on; its line says that editing is what is off. The rest have no
 * Craft application.
 */
export function ChatAttachmentOpen({ att, workspaceId, agentId, onClose, expanded = false, onExpandedChange, navigate = href => window.location.assign(href) }: Props) {
  const app = chatCraftApp(att.filename)
  const availability = useDocumentsAvailability(workspaceId)
  const ready = app?.opens ? appReady(app, availability) : false
  const [result, setResult] = useState<{ key: string; pageId?: string; reason?: string } | null>(null)
  const key = JSON.stringify([workspaceId, att.chatId, att.id])
  useEffect(() => {
    if (!app || !app.opens || ready !== true) return
    const controller = new AbortController()
    void openChatDocument({ workspaceId, agentId, chatId: att.chatId, attachmentId: att.id, signal: controller.signal })
      .then(r => { if (!controller.signal.aborted) setResult("pageId" in r ? { key, pageId: r.pageId } : { key, reason: r.reason }) })
      .catch(() => { if (!controller.signal.aborted) setResult({ key, reason: "The document couldn’t be opened — showing a preview" }) })
    return () => controller.abort()
  }, [key, ready]) // eslint-disable-line react-hooks/exhaustive-deps -- once per file and answer
  const current = result?.key === key ? result : null
  // P2a: the workbook goes to the Sheet panel beside the chat (one editor per document in this tab); Files closes.
  const panel = useSheetPanel()
  const handTo = sheetPanelFor(panel, app, att.chatId, current?.pageId)
  const handed = useRef<string | null>(null)
  useEffect(() => {
    if (!handTo?.openFile || !current?.pageId || handed.current === key) return
    handed.current = key
    handTo.openFile(current.pageId, { chatId: att.chatId, attachmentId: att.id, filename: att.filename, agentId, edited: Boolean(att.modifiedAt) })
    onClose()
  }, [handTo, current?.pageId, key]) // eslint-disable-line react-hooks/exhaustive-deps -- once per file

  if (!app) return <ChatAttachmentPreview att={att} workspaceId={workspaceId} agentId={agentId} onClose={onClose} />
  const fallback = (reason: string) => <ChatAttachmentPreview att={att} workspaceId={workspaceId} agentId={agentId} onClose={onClose} notice={reason} />
  if (!app.opens) return fallback(chatCraftFallbackReason(app, att.filename))
  if (ready === false && app.id === "pdfcraft" && !availability.isError) return fallback("PDF editing isn’t turned on — showing a read-only preview")
  if (ready === false) return fallback(availability.isError ? `${app.label} couldn’t be confirmed — showing a preview` : `${app.label} isn’t turned on — showing a preview`)
  if (current?.reason) return fallback(current.reason)
  if (handTo) return <p role="status" data-testid="chat-attachment-opening" className="p-4 text-sm text-muted-foreground">Opening in {app.label}…</p>
  return <ChatCraftDocument att={att} app={app} workspaceId={workspaceId} agentId={agentId} pageId={current?.pageId} onClose={onClose}
    expanded={expanded} onExpandedChange={onExpandedChange} navigate={navigate} />
}

function ChatCraftDocument({ att, app, workspaceId, agentId, pageId, onClose, expanded, onExpandedChange, navigate }: {
  att: ChatAttachment; app: ChatCraftApp; workspaceId: string; agentId: string; pageId?: string; onClose: () => void
  expanded: boolean; onExpandedChange?: (expanded: boolean) => void; navigate: (href: string) => void
}) {
  const Icon = fileKindIcon(att.filename)
  const [status, setStatus] = useState<NativeCraftHostStatus>()
  const [sharing, setSharing] = useState(false)
  const [message, setMessage] = useState<string | null>(null)
  const dirty = Boolean(status?.dirty)
  // P1b: the document this chat's next message is sent beside — the file at once, its page and version once the
  // editor shows them. A claim the server checks; it never lets the agent change the document.
  useReportOpenDocument(att.chatId, { attachment_id: att.id, page_id: pageId, version: status?.ready ? versionNumber(status.version) : undefined,
    format: fileFormat(att.filename), view: status?.ready && status.editing ? "editing" : "viewing" })
  // What the leave question calls it: "Leave this Sheet?", otherwise "Leave this document?".
  const what = app.id === "gridcraft" ? "Sheet" : "document"
  // The editor's own leave routine, the same for every Craft editor: Sheet and Word finish the save, wait for the
  // server to confirm it and only then give the lease back; PDF, CAD and FigCraft can't be asked to save, so changes
  // not saved in the app keep them open. Each says what leaving came to.
  const leaveRef = useRef<(() => Promise<NativeLeaveOutcome>) | null>(null)
  const [leaving, setLeaving] = useState(false)
  // Why Back kept the editor open, with Try again; cleared by the next Back, or once the editor reports a newly
  // confirmed save with nothing unsaved (the notice would otherwise contradict the bar's "Saved").
  const [kept, setKept] = useState<string | null>(null)
  const savedVersion = status?.savedVersion
  const clean = Boolean(status && !status.dirty && status.phase === "saved")
  useEffect(() => { if (savedVersion && clean) setKept(null) }, [savedVersion, clean])
  // A version saved here, before the attachment list caught up: the original upload is then a separate download.
  const [savedHere, setSavedHere] = useState(false)
  const edited = Boolean(att.modifiedAt) || savedHere
  const back = async () => {
    if (leaving) return
    setKept(null)
    const leave = leaveRef.current
    if (!leave) {
      if (dirty && !(await confirmLeaveUnsavedSheet(what))) return
      onClose()
      return
    }
    setLeaving(true)
    let outcome: NativeLeaveOutcome
    try { outcome = await leave() } catch { outcome = { state: "unsaved", reason: "local-only" } } finally { setLeaving(false) }
    // Saved and released, or saved with the release left to a keepalive and the lease's expiry: close.
    if (nativeLeaveCloses(outcome)) { onClose(); return }
    if (outcome.state === "busy") { setKept("Still finishing a change. The document stays open."); return }
    // Real unsaved work: the save was not confirmed, or a change exists only in this browser. The editor stays
    // with its local draft and the save state; leaving anyway is the person's explicit choice.
    setKept(outcome.reason === "save-unconfirmed" ? "Your last changes are not confirmed as saved. The document stays open."
      : outcome.reason === "save-refused" ? "Not saved: the editor can’t save your last change, as its notice says. Leaving loses it. The document stays open."
      : outcome.reason === "not-saved-in-app" ? `Your changes are not saved yet. Save in ${app.label} to keep them, or leave without saving. The document stays open.`
      : "Some changes are only in this browser. The document stays open.")
    if (await confirmLeaveUnsavedSheet(what)) { setKept(null); onClose() }
  }
  const share = async () => {
    if (!pageId) return
    setSharing(true); setMessage(null)
    try {
      const shared = await shareChatDocument({ workspaceId, agentId, chatId: att.chatId, attachmentId: att.id, confirm: confirmShareUncalculated })
      if ("pageId" in shared) navigate(artifactsItemHref(workspaceId, shared.pageId))
      else setMessage(shared.error || null)
    } finally { setSharing(false) }
  }
  return <section aria-label={`${att.filename} in ${app.label}`} data-testid="chat-attachment-craft" data-app={app.id} data-page={pageId ?? ""}
    data-version={status?.ready ? status.version ?? "" : ""} data-editing={status?.ready && status.editing ? "true" : "false"}
    className="flex min-h-0 flex-1 flex-col bg-background">
    <header className="flex h-12 shrink-0 items-center gap-1.5 border-b px-2">
      <Button type="button" variant="ghost" size="icon" aria-label="Back to files" aria-busy={leaving} disabled={leaving} onClick={() => void back()} className="size-8 shrink-0 coarse:size-[44px]">
        <ArrowLeft className="size-4" aria-hidden />
      </Button>
      <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      <h2 className="min-w-0 flex-1 truncate text-sm font-semibold" title={att.filename}>{att.filename}</h2>
      <span data-testid="chat-attachment-app" className="shrink-0 rounded-full border px-2 py-0.5 text-xs text-muted-foreground">{app.label}</span>
      <Button type="button" size="sm" variant="ghost" disabled={!pageId || sharing} onClick={() => void share()} className="coarse:min-h-[44px]"
        title="Puts this document into Artifacts, where it can be shared with the crew. Until then it stays in this chat.">
        <Share2 className="size-3.5" aria-hidden />Share as artifact
      </Button>
      {edited && <Button asChild size="icon" variant="ghost" className="size-8 coarse:size-[44px]">
        <AuthenticatedDownload href={chatAttachmentHref(workspaceId, agentId, att.chatId, att.id, "original")} download={att.filename}
          aria-label={`Download the original upload of ${att.filename}`} title="Download the original upload">
          <History className="size-4" aria-hidden />
        </AuthenticatedDownload>
      </Button>}
      {/* The last saved version in the file's own format (a Word document exported as .docx); the upload until a save. */}
      <Button asChild size="icon" variant="ghost" className="size-8 coarse:size-[44px]">
        <AuthenticatedDownload href={chatAttachmentHref(workspaceId, agentId, att.chatId, att.id)} download={att.filename} aria-label={`Download ${att.filename}`} title="Download the last saved version">
          <Download className="size-4" aria-hidden />
        </AuthenticatedDownload>
      </Button>
      {onExpandedChange && <Button type="button" variant="ghost" size="icon" aria-pressed={expanded} aria-label={expanded ? "Show chat alongside" : "Expand"} onClick={() => onExpandedChange(!expanded)} className="size-8 coarse:size-[44px]">
        {expanded ? <Minimize2 className="size-4" aria-hidden /> : <Maximize2 className="size-4" aria-hidden />}
      </Button>}
    </header>
    {message && <p role="alert" className="border-b px-3 py-2 text-xs text-muted-foreground">{message}</p>}
    {kept && <div role="status" data-testid="chat-attachment-kept" className="flex flex-wrap items-center gap-2 border-b px-3 py-1.5 text-xs text-muted-foreground">
      <span className="min-w-0 flex-1">{kept}</span>
      <Button type="button" size="xs" variant="outline" disabled={leaving} onClick={() => void back()} className="coarse:min-h-[44px]">Try again</Button>
    </div>}
    <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto">
      {pageId
        ? <ArtifactNativeEditor workspaceId={workspaceId} pageId={pageId} fallback={null} onStatus={setStatus} leaveRef={leaveRef}
            onSaved={version => { if (version !== "1") setSavedHere(true); announceChatAttachments(att.chatId) }} />
        : <p role="status" data-testid="chat-attachment-opening" className="p-4 text-sm text-muted-foreground">Opening in {app.label}…</p>}
    </div>
  </section>
}

/** The file name's extension in lower case, the open document's format hint. */
function fileFormat(name: string): string | undefined {
  const dot = name.lastIndexOf(".")
  return dot > 0 ? name.slice(dot + 1).toLowerCase() : undefined
}
