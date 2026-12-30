"use client"
import { keyboardAwaited } from "@/components/ui/confirm-host"
import { SheetIcon } from "./sheet-icon"
import { useCallback, useContext, useEffect, useLayoutEffect, useRef, useState, type MutableRefObject } from "react"
import { Maximize2, Minimize2, Share2, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { HintTooltip } from "@/components/ui/hint-tooltip"
import { usePage } from "@/hooks/use-pages"
import { useUnsavedNavigationGuard } from "@/hooks/use-unsaved-navigation-guard"
import { useLongWait } from "@/components/features/artifacts-library/opening-surface"
import { ArtifactNativeEditor } from "@/components/features/artifacts-library/native-editor"
import { ACCESS_REMOVED, askEditorToLeave, keepTyping, mayHoldWork, saveUnknown, TYPING_PAUSED, useLeaving, whileInSight } from "@/components/features/pages/ask-editor-to-leave"
import type { NativeLeave, NativeCraftHandBack, NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import { editorFrameSupported } from "@/components/features/pages/workbook-editor-host"
import { secureAddressMissing } from "@/lib/secure-address"
import { artifactsItemHref } from "../artifacts-href"
import { DocumentArrived, DocumentPaused, useHandoverQuiet } from "@/components/features/pages/document-handover"
import { confirmLeaveUnsavedSheet, confirmShareUncalculated } from "./confirm-unsaved-sheet"
import type { SheetChatFile } from "./sheet-panel-context"
import { useCraftAgentActivity } from "@/lib/craft-agent-activity"
import { announceChatAttachments } from "@/lib/crew-files/live-events"
import { shareChatDocument } from "@/lib/crew-files/chat-document"
import { shortFileName } from "@/lib/short-file-name"
import { cn } from "@/lib/utils"
import { DocumentOnScreen, UNSEEN_OPACITY, useReportOpenDocument, versionNumber } from "../open-document"

/** After this long without the editor being ready, say that a large Sheet takes a while. */
const SLOW_MS = 5000
/** A realtime Sheet read but still starting its editing says "Opening…" at most this long, then what it is. */
const STARTING_MS = 5000
/** From this many seconds a save says that a large workbook takes a while (a large one can take about half a minute). */
const SLOW_SAVE_S = 10

/** What a state means, in one sentence, for the states a person may not read at once. */
function stateHint(status: NativeCraftHostStatus | undefined, state: string): string | undefined {
  if (state.startsWith("Viewing")) return status?.version ? `You are looking at saved version ${status.version}. Click a cell to start editing.` : "You are looking at the saved workbook. Click a cell to start editing."
  if (state === "Conflict") return "The workbook changed meanwhile. Your edits are kept here; nothing is lost."
  return undefined
}

/** Whether the person's work is safe, in words. "Saved" only from a confirmed save. */
/** Behind "Not saved yet" while this browser has no room for a copy; the narrow badge has no room for it either. */
const NO_COPY_HINT = "This browser has no room for a copy. Keep this page open until your changes are saved."
/** A revision is named only once the server acknowledged it; never while a save is on its way. */
function saveState(status: NativeCraftHostStatus | undefined): string {
  if (!status?.editing) return status?.version ? `Viewing · version ${status.version}` : "Viewing"
  if (status.conflict) return "Conflict"
  if (status.phase === "uncertain") return "Save not confirmed"
  if (status.phase === "saving") return "Saving…"
  if (status.dirty) return status.notKept ? "Not saved" : "Not saved yet"
  return status.savedVersion ? `Saved · version ${status.savedVersion}` : "Editing"
}

/**
 * A native Sheet beside the chat: the same single-editor host the Artifacts
 * detail mounts, with its own lock, save and recovery. It stays mounted while
 * another pane is shown or the chat goes on (opening a large Sheet takes long),
 * and is unmounted only when the person closes it, after a confirmation when
 * something is unsaved. While the agent holds the lock the host shows the
 * Sheet read-only and says so; nothing here takes or releases a lock.
 */
export function SheetSidePanel({ workspaceId, pageId, hidden, drawn = false, expanded, onExpandedChange, onClose, onClosing, onBack, opensNext = false, onCancelNext, dirtyRef, handBackRef, prepareLeaveRef: suppliedPrepareLeaveRef, onStatus, onStayed, agentPending, opener, realtimeChatId, chatFile, agentName, agentRunning = false, navigate = href => window.location.assign(href), nameRef, coveredBy, onReveal }: {
  realtimeChatId?: string
  /** The chat file this Sheet was opened from in Files (P2a): Share as artifact, and Files told of each save. */
  chatFile?: SheetChatFile
  /** The agent of the chat, as the conflict notice names it. */
  agentName?: string
  /** A realtime Sheet: the agent runs a turn that was given this Sheet (its progress line stays active until that ends). */
  agentRunning?: boolean
  /** Where "Share as artifact" goes once the document is in Artifacts. */
  navigate?: (href: string) => void
  workspaceId: string
  pageId: string
  hidden: boolean
  /** While hidden, for whatever reason, stay drawn, unseen and out of reach: the editor saves only while it is drawn. */
  drawn?: boolean
  expanded: boolean
  onExpandedChange: (expanded: boolean) => void
  onClose: () => void
  /** Closing began (it saves first, which takes a while), or the person stayed after all. Not called when it closes. */
  onClosing?: (closing: boolean) => void
  /** Opens the Sheet this one took the place of; offered when this one can't be opened. */
  onBack?: () => void
  /** Something was opened while this Sheet closes, and takes its place once it is closed. */
  opensNext?: boolean
  /** Close pressed again meanwhile: what was to open next is off, the Sheet only closes. */
  onCancelNext?: () => void
  /** Whether this Sheet may hold unsaved work, also while it can be typed in. Kept current for the chat, which asks before it replaces this Sheet with another. */
  dirtyRef?: MutableRefObject<boolean>
  /** Filled with the way to give the person's edit access back before a message lets the agent change the Sheet. */
  handBackRef?: MutableRefObject<(() => Promise<NativeCraftHandBack>) | null>
  prepareLeaveRef?: MutableRefObject<NativeLeave<boolean> | null>
  /** What the header calls this Sheet, once that is known. Kept current for the chat. */
  nameRef?: MutableRefObject<string | undefined>
  /** The name of the document that lies over this Sheet. */
  coveredBy?: string
  /** Brings the panel in sight, before a question about what is in it. */
  onReveal?: () => void
  onStatus?: (status: NativeCraftHostStatus | undefined) => void
  /** Asked whether to leave the chat with unsaved changes, the person chose to stay: this Sheet has to be seen, also where it was hidden. */
  onStayed?: () => void
  /** A message let the agent change this Sheet and the agent has not taken it yet. */
  agentPending?: boolean
  /** What the person pressed to open this Sheet: the keyboard moves into the panel only while it is still there (never from where they type). */
  opener?: Element | null
}) {
  const { page, accessDenied, refetch } = usePage(workspaceId, `@${pageId}`)
  const [status, setStatus] = useState<NativeCraftHostStatus>()
  const localPrepareLeaveRef = useRef<NativeLeave<boolean> | null>(null)
  const prepareLeaveRef = suppliedPrepareLeaveRef ?? localPrepareLeaveRef
  const prepareLeave = useCallback((kept?: () => void, staying?: AbortSignal) => prepareLeaveRef.current?.(kept, staying) ?? Promise.resolve(!realtimeChatId), [prepareLeaveRef, realtimeChatId])
  // Asked whenever the Sheet can be typed in: the last key, or the cell still being typed in, may not have been
  // reported as a change yet. With nothing new nothing is saved and the person is asked nothing.
  const latestStatus = useRef(status)
  latestStatus.current = status
  const askEditor = useCallback(async () => {
    const editor = prepareLeaveRef.current
    const left = await askEditorToLeave(prepareLeave, () => latestStatus.current, answer => !answer, editor)
    return { closes: left === "kept" || left === true, unconfirmed: saveUnknown(editor, left, latestStatus.current) }
  }, [prepareLeave, prepareLeaveRef])
  const stayed = useRef(onStayed)
  stayed.current = onStayed
  const outOfSight = useRef(hidden)
  outOfSight.current = hidden
  // The Sheet the question was about comes in sight, and only then the keyboard goes back to it.
  const stayHere = useCallback(() => {
    stayed.current?.()
    keepTyping(whileInSight(prepareLeaveRef.current?.focusEditor, () => !outOfSight.current))
  }, [prepareLeaveRef])
  const ask = useRef<(unconfirmed: boolean) => Promise<boolean>>(async () => false)
  // Leaving the chat with a change not saved yet saves it first and waits for the server; only when it can't
  // be saved is the person asked (Leave without saving or Keep editing), never left behind as a silent draft.
  const [saveOrAsk, leaving] = useLeaving(useCallback(async () => {
    const { closes, unconfirmed } = await askEditor()
    return { leaves: closes, ask: async () => {
      const leaves = await ask.current(unconfirmed)
      if (!leaves) stayHere()
      return leaves
    } }
  }, [askEditor, stayHere]))
  // It agreed to close: what waited opens in the same moment, before this panel and its guard are gone.
  const closed = useRef(false)
  const [closeCount, setCloseCount] = useState(0)
  useLayoutEffect(() => { closed.current = false }, [closeCount])
  useUnsavedNavigationGuard(leaving || Boolean(status?.holderIsMe) || mayHoldWork(status), "", saveOrAsk, { done: closed, closer: prepareLeaveRef })
  useEffect(() => { if (dirtyRef) dirtyRef.current = mayHoldWork(status) }, [dirtyRef, status])
  useEffect(() => () => { if (dirtyRef) dirtyRef.current = false }, [dirtyRef])
  // P1b: while shown and open, this Sheet is the document beside the chat a message tells the agent about.
  // A chat file of this chat also names its attachment; the server maps either to the same document.
  const name = chatFile?.filename || page?.name || undefined
  const title = name || "Sheet"
  // The question says which Sheet it means, also one in sight: the panel may be closed under it. Without a name to say,
  // the Sheet stays in sight for as long as it is asked about.
  const asking = useRef(false)
  const reveal = useRef(onReveal)
  reveal.current = onReveal
  ask.current = async unconfirmed => {
    if (hidden) onReveal?.()
    asking.current = true
    try {
      return await confirmLeaveUnsavedSheet("Sheet", unconfirmed, undefined, hidden || shortFileName(name) ? { leaves: name, over: coveredBy } : undefined)
    } finally { asking.current = false }
  }
  useEffect(() => { if (hidden && asking.current && !shortFileName(name)) reveal.current?.() }, [hidden, name])
  useEffect(() => { if (nameRef) nameRef.current = name }, [nameRef, name])
  useReportOpenDocument(realtimeChatId, hidden || !status?.ready ? null
    : { attachment_id: chatFile?.chatId === realtimeChatId ? chatFile?.attachmentId : undefined, page_id: pageId,
        version: versionNumber(status.version), format: "xlsx", view: status.editing ? "editing" : "viewing" }, title)
  const statusSink = useRef(onStatus)
  statusSink.current = onStatus
  useEffect(() => { statusSink.current?.(status) }, [status])
  useEffect(() => () => { statusSink.current?.(undefined) }, [])
  // Closing with a change not saved yet saves it at once (a realtime Sheet need not wait out its autosave) and
  // closes once the server confirmed it; a change that can't be saved asks first.
  const [closing, setClosing] = useState(false)
  const close = useCallback(async () => {
    if (closing) { onCancelNext?.(); return }
    const asks = mayHoldWork(status) && Boolean(prepareLeaveRef.current) && Boolean(realtimeChatId || !status?.dirty)
    if (asks || status?.dirty) {
      onClosing?.(true)
      let closes = false, unconfirmed = saveUnknown(prepareLeaveRef.current, undefined, status)
      try {
        if (asks) {
          setClosing(true)
          try { ({ closes, unconfirmed } = await askEditor()) } finally { setClosing(false) }
        }
        closes ||= await ask.current(unconfirmed)
      } finally { if (!closes) onClosing?.(false) }
      if (!closes) { stayHere(); return }
    }
    // Until this panel is taken away: a press may come after `onClose` and before that, and would be refused for a Sheet
    // that is gone. A panel that stays after all, once that is drawn, guards itself again.
    closed.current = true
    try { onClose() } finally { setCloseCount(count => count + 1) }
  }, [closing, status, onClose, onClosing, onCancelNext, askEditor, stayHere, prepareLeaveRef, realtimeChatId])
  // A large Sheet takes long to open: say so once it has, and keep the panel alive.
  const ready = Boolean(status?.ready)
  // In a browser that can't run the editor nothing is on its way.
  const noEditor = !editorFrameSupported()
  // The header says the same reason as the body under it.
  const [unconfirmed, setUnconfirmed] = useState(false)
  /** No editor comes: what is shown in its place says why, or shows the document. */
  const [withoutEditor, setWithoutEditor] = useState(false)
  // The server answers "disabled" for a document that is deleted or not this person's, and also where the editor is off:
  // only the page's own refusal tells them apart.
  const [noEditing, setNoEditing] = useState(false)
  // Deleted, or no longer shared with this person, before it was ever read here: nothing is on its way. An editor that
  // had opened says itself what became of its access and of the unsaved work.
  const [wasReady, setWasReady] = useState(false)
  useEffect(() => { if (ready) setWasReady(true) }, [ready])
  const gone = Boolean(accessDenied) && (unconfirmed || noEditing) && !wasReady && !ready
  // The page may have been read while this person still had access, and stays fresh in memory for a while: an editor that
  // does not open is the moment to ask for it again.
  const asksPage = (unconfirmed || noEditing) && !wasReady && !ready && !accessDenied
  const askPage = useRef(refetch)
  askPage.current = refetch
  useEffect(() => { if (asksPage) void askPage.current() }, [asksPage])
  const [slow, setSlow] = useState(false)
  useEffect(() => {
    if (ready) { setSlow(false); return }
    const timer = setTimeout(() => setSlow(true), SLOW_MS)
    return () => clearTimeout(timer)
  }, [ready])
  // A save of a large workbook recalculates it on the server: after a few seconds say so, so it never looks frozen.
  const saving = status?.phase === "saving"
  // A quick opening says nothing: the words would only flicker.
  const longOpening = useLongWait(!ready)
  // Editing goes on meanwhile; the line counts the seconds, so a long save never looks frozen.
  const [savingFor, setSavingFor] = useState(0)
  useEffect(() => {
    setSavingFor(0)
    if (!saving) return
    const started = Date.now()
    const timer = setInterval(() => setSavingFor(Math.floor((Date.now() - started) / 1000)), 1000)
    return () => clearInterval(timer)
  }, [saving])
  const savingLine = savingFor < 1 ? "Saving…" : `Saving… ${savingFor} s${savingFor >= SLOW_SAVE_S ? " · A large workbook can take up to half a minute to save." : ""}`
  // Covered by another document counts as gone from the screen too: the editor keeps a copy here at that moment.
  const onScreen = useContext(DocumentOnScreen) && !hidden
  const headingRef = useRef<HTMLHeadingElement>(null)
  useEffect(() => {
    if (hidden) return
    const active = document.activeElement
    // Nobody has the keyboard: a document that just got the screen back may be about to take it itself.
    if (!active || active === document.body ? !keyboardAwaited() : active === opener) headingRef.current?.focus()
  }, [hidden]) // eslint-disable-line react-hooks/exhaustive-deps -- each time it is shown
  // A chat file is called what it was uploaded as, as Files and the editor inside call it.
  // A chat file: Files hears of every save at once (the server's hint follows). The last saved version and the
  // original upload (version 1) download from the bar's menu, as for every Sheet.
  const savedVersion = status?.savedVersion
  useEffect(() => {
    if (chatFile && savedVersion) announceChatAttachments(chatFile.chatId)
  }, [chatFile?.chatId, savedVersion]) // eslint-disable-line react-hooks/exhaustive-deps -- once per confirmed save
  const [sharing, setSharing] = useState(false)
  const [shareError, setShareError] = useState<string | null>(null)
  const share = async () => {
    if (!chatFile || sharing) return
    setSharing(true); setShareError(null)
    try {
      const shared = await shareChatDocument({ workspaceId, agentId: chatFile.agentId, chatId: chatFile.chatId, attachmentId: chatFile.attachmentId, confirm: confirmShareUncalculated })
      if ("pageId" in shared) navigate(artifactsItemHref(workspaceId, shared.pageId))
      else setShareError(shared.error || null)
    } finally { setSharing(false) }
  }
  const realtime=Boolean(realtimeChatId)
  // The names and cells of a step are content: only a person whom the server lets edit this Sheet is told.
  const agentStep = useCraftAgentActivity(pageId, status?.ready && status.canEdit && !status.accessAsked ? "gridcraft" : undefined, workspaceId)
  const agentHolds = !realtime && status?.holder?.kind === "agent" && !status.holderIsMe
  // The host's bar (who edits, the saved-values badge, the menu) renders into this element.
  const [bar, setBar] = useState<HTMLDivElement | null>(null)
  // The agent changed cells the person also changed: their values are kept for Compare, never a plain "Saved".
  const agentConflict = Boolean(status?.agentConflicts)
  // J: read, but whether this person edits is not known yet: "Opening…", never a passing "Read only".
  const starting = Boolean(status?.starting)
  const [startingTooLong, setStartingTooLong] = useState(false)
  useEffect(() => {
    setStartingTooLong(false)
    if (!starting) return
    const timer = setTimeout(() => setStartingTooLong(true), STARTING_MS)
    return () => clearTimeout(timer)
  }, [starting])
  // "Saving…" only while a save is on its way; an edit waiting for the autosave is "Not saved yet".
  const liveState = status?.offlineText ? status.offlineText
    : closing && status?.dirty ? "Saving…"
    : !ready ? (status?.dirty ? "Not saved" : "Opening…")
    : agentConflict ? "Conflict"
    : status?.conflict || status?.phase === "draft" || status?.phase === "uncertain" ? "Not saved"
    : saving ? "Saving…"
    : status?.dirty ? (status.notKept ? "Not saved" : "Not saved yet")
    : status?.editing ? "Saved" : starting && !startingTooLong ? "Opening…" : "Read only"
  const paused = Boolean(status?.typingPaused) && !status?.offlineText
  const quiet = useHandoverQuiet(paused)
  // Proven by the editor, which says so in the place of the Sheet: it is not opening any more, nor only disconnected.
  const removed = Boolean(status?.accessRemoved) && !gone && !noEditor
  const state = gone ? "Not available" : removed ? ACCESS_REMOVED : closing && opensNext ? "Opening…" : paused && !noEditor ? TYPING_PAUSED : noEditor ? (unconfirmed ? "Access not confirmed" : secureAddressMissing() ? "Needs https" : "Can’t open in this browser") : realtime ? liveState : agentHolds && agentStep ? agentStep : agentPending && !agentHolds && ready ? "Waiting for the agent…" : !ready ? (slow ? "Calculating the workbook… a large one can take a minute." : "Opening the Sheet…") : saving && status?.editing ? savingLine : saveState(status)
  const noCopy = status?.noCopy === true
  const hint = removed ? undefined : noCopy ? NO_COPY_HINT : realtime ? undefined : stateHint(status, state)
  const tone = noEditor || gone ? "plain" : removed ? "warn" : realtime && status?.offlineText ? "warn" : !ready || paused || realtime && starting && !startingTooLong || saving || agentHolds || agentPending ? "busy" : status?.conflict || agentConflict || status?.editing && (status.dirty || status.phase === "uncertain") ? "warn" : status?.editing && status.savedVersion ? "ok" : "plain"
  return <section aria-label="Sheet editor" hidden={hidden && !drawn} inert={hidden && drawn} aria-hidden={hidden && drawn || undefined} data-unseen={hidden && drawn || undefined} style={hidden && drawn ? { opacity: UNSEEN_OPACITY } : undefined} data-testid="sheet-side-panel" data-can-edit={status?.canEdit === true && !noEditor} data-expanded={expanded} data-version={status?.ready ? status.version ?? "" : ""}
    className={cn("flex h-full min-w-0 flex-col overflow-hidden border-l bg-background", hidden && drawn && "pointer-events-none absolute inset-0")}
    onKeyDown={event => { if (event.key === "Escape" && !event.defaultPrevented && !status?.dirty) { event.preventDefault(); event.stopPropagation(); void close() } }}>
    {(gone || removed || noEditor || withoutEditor || status && (ready || !status.opening) && !paused) && <DocumentArrived />}{paused && <DocumentPaused />}
    {/* Two rows that never get wider than the panel: close, name, save state (in words, readable without
        colour) and expand; then who edits, the actions and the menu. */}
    <header data-testid="sheet-panel-header" className="flex shrink-0 flex-col gap-1 overflow-x-hidden border-b border-t-2 border-t-sheet px-2 py-1.5">
      <div data-testid="sheet-panel-title-row" className="flex min-w-0 items-center gap-1.5">
        <Button type="button" variant="ghost" size="icon" className="size-8 shrink-0" aria-label="Close Sheet" aria-busy={closing} disabled={closing && !opensNext} onClick={() => void close()}><X className="size-4" aria-hidden /></Button>
        <SheetIcon size="sm" />
        <h2 ref={headingRef} tabIndex={-1} className="min-w-0 flex-1 truncate text-sm font-semibold outline-none">{title}</h2>
        {(() => {
          // The editor says a lost connection to screen readers itself: here the same words would be read out twice.
          const badge = <span aria-live={quiet ? "off" : undefined} role={status?.offlineText && state === status.offlineText ? undefined : "status"} data-testid="sheet-panel-state" data-editing={Boolean(status?.editing)} data-dirty={Boolean(status?.dirty)} data-holds-work={mayHoldWork(status)} data-version={status?.version} data-tone={tone} data-quiet={!noEditor && !gone && !removed && !ready && !longOpening && !status?.dirty && !status?.offlineText} title={hint ? undefined : state} tabIndex={hint ? 0 : undefined}
            className="min-w-0 max-w-[50%] shrink truncate rounded-full border px-2 py-0.5 text-xs text-muted-foreground data-[quiet=true]:invisible data-[tone=warn]:border-warn/50 data-[tone=warn]:text-foreground">{state}</span>
          return hint ? <HintTooltip hint={hint}>{badge}</HintTooltip> : badge
        })()}
        {/* Always there, so that a screen reader says it when it appears; the badge is made anew with its hint. */}
        <span role="status" data-testid="sheet-panel-no-copy" className="sr-only">{noCopy ? NO_COPY_HINT : ""}</span>
        <Button type="button" variant="ghost" size="icon" className="size-8 shrink-0" aria-label={expanded ? "Show chat alongside" : "Expand Sheet"} aria-pressed={expanded} onClick={() => onExpandedChange(!expanded)}>
          {expanded ? <Minimize2 className="size-4" aria-hidden /> : <Maximize2 className="size-4" aria-hidden />}
        </Button>
      </div>
      {chatFile && <div data-testid="sheet-panel-file" className="flex min-w-0 flex-wrap items-center gap-1">
        <Button type="button" size="sm" variant="ghost" disabled={sharing} onClick={() => void share()} className="coarse:min-h-[44px]"
          title="Puts this document into Artifacts, where it can be shared with the crew. Until then it stays in this chat.">
          <Share2 className="size-3.5" aria-hidden />Share as artifact
        </Button>
      </div>}
      {shareError && <p role="alert" className="text-xs text-muted-foreground">{shareError}</p>}
      <div ref={setBar} data-testid="sheet-panel-bar" className="flex min-w-0 flex-wrap items-center gap-1.5 empty:hidden" />
    </header>
    {/* Always there and always the same height: only its look changes while something is in progress. */}
    <div aria-hidden data-testid="sheet-panel-progress" data-active={!ready && !noEditor && !gone && !removed || saving || agentHolds || Boolean(agentPending) || realtime && agentRunning}
      className="h-0.5 shrink-0 overflow-hidden bg-transparent data-[active=true]:bg-primary/15">
      <div className="h-full w-full bg-primary opacity-0 transition-opacity [[data-active=true]>&]:opacity-60 motion-safe:[[data-active=true]>&]:animate-pulse" />
    </div>
    <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto">
      {gone ? <div role="alert" className="space-y-3 p-4 text-sm">
        <p>This Sheet is not available to you. It was deleted, or you no longer have access.</p>
        <div className="flex flex-wrap gap-2">
          {onBack && <Button type="button" size="sm" className="coarse:min-h-[44px]" onClick={onBack}>Back to the previous Sheet</Button>}
          <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => void refetch()}>Try again</Button>
        </div>
      </div> : <DocumentOnScreen.Provider value={onScreen}><ArtifactNativeEditor realtimeChatId={realtimeChatId} agentName={agentName} fileName={chatFile?.filename} workspaceId={workspaceId} pageId={pageId} fallback={null} onStatus={setStatus} onAvailability={answer => { setWithoutEditor(answer !== "loading" && answer !== "enabled"); setUnconfirmed(answer === "error"); setNoEditing(answer === "disabled") }} handBackRef={handBackRef} prepareLeaveRef={prepareLeaveRef}
        toolbar={bar} historyHref={artifactsItemHref(workspaceId, pageId)} openingText={false} /></DocumentOnScreen.Provider>}
    </div>
  </section>
}
