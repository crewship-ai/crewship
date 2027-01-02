"use client"

import { useEffect, useRef, useState, type ComponentProps, type MutableRefObject, type ReactNode } from "react"
import { History } from "lucide-react"
import { Button } from "@/components/ui/button"
import { useKeepDrawn } from "@/components/features/chat/artifact-context/open-document"
import { useSessionSafe } from "@/hooks/use-auth"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { prepareDocumentEditorCode } from "@/hooks/use-editor-code-ahead"
import { apiFetch } from "@/lib/api-fetch"
import { verifyNativeReadLoss } from "@/lib/mooring/native-read-loss"
import { appOffText, nativeAppOff, SERVER_CANNOT_RUN, SERVER_FAILED } from "@/lib/mooring/native-app-off"
import { NativeCraftEditorHost, type NativeCraftHandBack, type NativeCraftHostStatus, type NativeLeave } from "@/components/features/pages/native-craft-editor-host"
import type { PlaceLease } from "@/components/features/pages/native-craft-lease-bar"
import { NativeCraftPreview } from "@/components/features/pages/native-craft-preview"
import { FileCraftEditorHost } from "@/components/features/pages/file-craft-editor-host"
import { DocumentLeaveGuard } from "@/components/features/pages/document-leave-guard"
import { CraftEditorWait, craftEditorWaitState, WAIT_LONGEST_MS, type CraftEditorWaitState } from "@/components/features/pages/craft-editor-wait"
import { startEarlyOpen, type EarlyOpen } from "@/components/features/pages/native-early-open"
import { EditorBrowserNotice } from "./editor-browser-notice"
import { editorFrameSupported } from "@/components/features/pages/workbook-editor-host"
import { FileNeedsEdit } from "@/components/features/pages/file-needs-edit"
import { craftApp, isCraftFileApp } from "@/lib/mooring/craft-apps"
import { NativeCraftReaderHistory } from "@/components/features/pages/native-craft-reader-history"
import { OpeningSurface } from "./opening-surface"
import { ArtifactAgentMode, ArtifactAgentNote, ArtifactDrawerSection, useArtifactFrame } from "./frame"

/** History lives in the frame's drawer, never as a row above the editor (#5132). */
const inHistory = (node: ReactNode, presence?: ReactNode) => <ArtifactDrawerSection tab="history" label="History" icon={History}>{presence}{node}</ArtifactDrawerSection>
/**
 * The Craft agent task is the Edit mode of the Agent drawer, mounted only once
 * the server admits agents. Its form (and the agent directory it reads) mounts
 * the first time the Agent tab opens, never just because the artifact opened.
 */
const asEditMode = (form: ReactNode, kind?: "note") => kind === "note" ? <ArtifactAgentNote>{form}</ArtifactAgentNote> : <ArtifactAgentMode mode="edit"><OnceAgentOpened>{form}</OnceAgentOpened></ArtifactAgentMode>

/** Beside the open editor of a document: a side panel that is closed over it keeps drawing it. */
function StaysDrawn() {
  useKeepDrawn()
  return null
}

function OnceAgentOpened({ children }: { children: ReactNode }) {
  const frame = useArtifactFrame()
  const [seen, setSeen] = useState(false)
  const opened = frame === null || frame.drawerTab === "agent"
  useEffect(() => { if (opened) setSeen(true) }, [opened])
  return seen || opened ? <>{children}</> : null
}

/** A file editor (PDF, CAD, FigCraft, presentation) shows no proposals yet, so its Agent panel says where an agent can change the file. */
const FILE_AGENT_NOTE = "An agent can’t edit this file from here yet. To have an agent change it, open the file in a private chat and turn on Allow agent edits if it is available."

type State = "loading" | "enabled" | "preview" | "readonly" | "off" | "disabled" | "unsupported" | "failed" | "error"


/**
 * A native Word or Sheet opens inside its Artifacts detail: the same
 * single-editor host /pages/craft/editor mounts; its lock controls (who edits
 * now, ask for the handoff) sit in the frame's status popover. The server's availability answer decides, exactly
 * as on that route; without a confirmed editor or preview the detail keeps
 * what it showed before (`fallback`) under a notice that says why, and
 * nothing is opened or written. An unconfirmed answer can be asked again.
 */
export type NativeAvailability = Exclude<State, "off">

export function ArtifactNativeEditor({ workspaceId, pageId, fallback, onStatus, onSaved, onAvailability, placeLease, editorHidden, historyPresence, handBackRef, prepareLeaveRef, leaveRef, onStayed, onAsk, toolbar, historyHref, realtimeChatId, agentName, fileName, revision, application, readFirst, openingText = true }: { workspaceId: string; pageId: string; fallback: ReactNode
  /** The file's own name (a chat attachment), shown by the editor when the stored document carries none. For a file application, the name of a download. */
  fileName?: string
  /** The document's Craft application as the library lists it: the availability answer leaves it out for a person with Comment. */
  application?: string
  /** A file application's document to read, shown to a person who may edit it instead of the editor, which then does not open. */
  readFirst?: ReactNode
  /** Off where the surroundings already say that the document is opening. */
  openingText?: boolean
  /** From presence: a newer version is there, so a read-only preview reads it now. */
  revision?: string
  /** The chat's agent, as a realtime Sheet's conflict notice names it. */
  agentName?: string
  /** The panel beside the chat: the host's compact bar renders into this element (see NativeCraftEditorHost). */
  toolbar?: HTMLElement | null
  realtimeChatId?: string
  /** The version history link in that bar's menu. */
  historyHref?: string
  /** Where the lock controls render: the frame's status popover. */
  placeLease?: PlaceLease
  /** The body shows a reflowed read-only view instead of the editor surface (Word on a phone). */
  editorHidden?: boolean
  /** Rendered inside the History tab while it exists, so the body knows it can open it. */
  historyPresence?: ReactNode
  /** The host's save and lock state, for the frame's status chip. */
  onStatus?: (status: NativeCraftHostStatus) => void
  /** Runs once per save the server confirmed (Sheet, Word and the file applications alike), with the new version. */
  onSaved?: (version: string) => void
  /** Filled by the host with the way to give the edit access back. */
  handBackRef?: MutableRefObject<(() => Promise<NativeCraftHandBack>) | null>
  prepareLeaveRef?: MutableRefObject<NativeLeave<boolean> | null>
  /** Filled by the host with its leave routine, answering what leaving came to (saved, released, kept). */
  leaveRef?: MutableRefObject<NativeLeave | null>
  /** Asked whether to leave with unsaved changes, the person chose to stay. Not for a surface that asks itself. */
  onStayed?: () => void
  /** Right before that question: see `DocumentLeaveGuard`. */
  onAsk?: ComponentProps<typeof DocumentLeaveGuard>["onAsk"]
  /** The server's availability answer (editor, preview, read-only…), and why its editor can't open yet. */
  onAvailability?: (state: NativeAvailability, wait?: CraftEditorWaitState) => void }) {
  const session = useSessionSafe()
  // Sheet and Word report a confirmed save as a new savedVersion in their status.
  const lastSaved = useRef<string | undefined>(undefined)
  const status = (next: NativeCraftHostStatus) => {
    onStatus?.(next)
    if (next.savedVersion && next.savedVersion !== lastSaved.current) { lastSaved.current = next.savedVersion; onSaved?.(next.savedVersion) }
  }
  const humanId = session.status === "authenticated" ? session.data?.user?.id ?? null : null
  const scope = humanId ? JSON.stringify([humanId, workspaceId, pageId]) : null
  const [availability, setAvailability] = useState<{ scope: string; state: State; app?: string; application?: string; wait?: CraftEditorWaitState; early?: EarlyOpen; /** Access may have changed since: it opens nothing more. */ stale?: boolean }>()
  // The opening that ended, by its attempt: its surface never comes back over the editor.
  const [opened, setOpened] = useState<object>()
  const [noted, setNoted] = useState(false)
  const readsFirst = useRef(false)
  readsFirst.current = Boolean(readFirst)
  const chat = useRef(realtimeChatId)
  chat.current = realtimeChatId
  const waits = useRef(false)
  waits.current = availability?.scope === scope && availability?.wait !== undefined
  const [attempt, setAttempt] = useState(0)
  const [answered, setAnswered] = useState(0)
  // The question on its way, while there is one.
  const asking = useRef<AbortController | null>(null)
  /**
   * Access may have changed: an answer on its way, and a yes no editor was opened with yet, are not used any more, and
   * the server is asked again. An editor that is already open checks its own access and keeps the unsaved work.
   */
  const recheck = () => {
    const unopened = readsFirst.current && availability?.scope === scope && availability.state === "enabled"
    if (!asking.current && !waits.current && !unopened) return
    asking.current?.abort()
    if (unopened) setAvailability(now => now && { ...now, stale: true })
    setAttempt(n => n + 1)
  }
  // An open editor hears both too: a Sheet that only shows may be editable now, and a save may still wait for its answer.
  const [accessChanged, setAccessChanged] = useState(0)
  const [reconnected, setReconnected] = useState(0)
  useRealtimeEventSafe("page.access_recheck", event => { const id = event.payload.page_id; if (id === undefined || id === pageId) { recheck(); setAccessChanged(n => n + 1) } })
  useRealtimeEventSafe("realtime.reconnected", () => { recheck(); setAccessChanged(n => n + 1); setReconnected(n => n + 1) })
  useEffect(() => {
    if (!scope) return
    const abort = new AbortController()
    asking.current = abort
    const ended = () => { if (asking.current === abort) asking.current = null }
    // Anything short of the editor may mean this person lost native read, but
    // says neither way: a draft left here is erased only on proof.
    const proveReadLoss = () => { if (humanId) void verifyNativeReadLoss({ human: humanId, workspace: workspaceId, page: pageId }).catch(() => {}) }
    // While the editor is being prepared, its screen stays until another answer replaces it.
    setAvailability(now => now?.scope === scope && (now.wait || now.stale && readsFirst.current) ? now : { scope, state: "loading" })
    // The document is read meanwhile; only a host that may open it gets it, any other answer drops it.
    // An editor that is still being prepared opens nothing, so nothing is read for its next question.
    const early = readsFirst.current || waits.current || !editorFrameSupported() ? undefined : startEarlyOpen({ workspaceId, pageId, chatId: chat.current })
    const request = `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/availability?${new URLSearchParams({ workspace_id: workspaceId })}`
    void apiFetch(request, { signal: abort.signal, cache: "no-store", redirect: "error" }).then(async response => {
      if (!response.ok) throw Error("native_availability_unconfirmed")
      const value: unknown = await response.json()
      const fields = value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {}
      const off = nativeAppOff(fields)
      const state: State = off ? "off" : fields.enabled === true && fields.can_edit === true ? "enabled" : fields.preview_enabled === true ? "preview" : fields.enabled === true ? "readonly" : fields.server_unsupported === true ? "unsupported" : fields.server_failed === true ? "failed" : "disabled"
      if (abort.signal.aborted) return
      ended()
      const application = typeof fields.application === "string" ? fields.application : undefined
      const wait = craftEditorWaitState(fields)
      const opens = !wait && (state === "enabled" || isCraftFileApp(application) && (state === "readonly" || state === "preview"))
      if (!opens) early?.discard()
      if (opens && state === "enabled" && editorFrameSupported() && (application === "gridcraft" || application === "wordcraft")) {
        prepareDocumentEditorCode(fields.editor_code)
      }
      setAvailability({ scope, state, app: off ?? undefined, application, wait, early: opens ? early : undefined })
      setAnswered(n => n + 1)
      if (state !== "enabled") proveReadLoss()
    }).catch(() => {
      early?.discard()
      if (abort.signal.aborted) return
      ended()
      setAnswered(n => n + 1)
      // A server that restarts meanwhile answers nothing: keep waiting, and keep what is read, which checks its own access.
      setAvailability(now => now?.scope === scope && (now.stale ? readsFirst.current : now.wait) ? now : { scope, state: "error" })
      proveReadLoss()
    })
    return () => { ended(); abort.abort(); early?.discard() }
  }, [scope, humanId, workspaceId, pageId, attempt])

  // Edit after a new question that failed: the server is asked once more before an editor opens.
  const mustAsk = !readFirst && availability?.scope === scope && availability.stale === true
  useEffect(() => { if (mustAsk && !asking.current) setAttempt(n => n + 1) }, [mustAsk])

  // A previous person's or document's answer never authorizes this render.
  // Nor does one from before a change of access: what is read stays meanwhile, the editor waits for the new answer.
  const state = availability?.scope === scope && !(availability.stale && !readFirst) ? availability.state : "loading"
  // The frame treats an application turned off like any read-only answer.
  const wait = availability?.scope === scope ? availability.wait : undefined
  const reported: NativeAvailability = state === "off" || wait && state === "enabled" ? "readonly" : state === "unsupported" || state === "failed" ? "disabled" : state
  useEffect(() => { onAvailability?.(reported, wait) }, [reported, wait]) // eslint-disable-line react-hooks/exhaustive-deps -- report each answer once
  // This browser can't run the Word and Sheet editors, so there is nothing to wait for while one is being prepared.
  const known = availability?.application ?? application
  const noEditorHere = (state === "enabled" || state === "preview") && !editorFrameSupported() && (!wait || wait === "preparing" && (known === "wordcraft" || known === "gridcraft"))
  // Only the download of a Sheet needs the prepared server: ask again quietly until it is.
  const asksQuietly = noEditorHere && Boolean(wait)
  useEffect(() => {
    if (!asksQuietly) return
    const timer = setTimeout(() => setAttempt(n => n + 1), WAIT_LONGEST_MS)
    return () => clearTimeout(timer)
  }, [asksQuietly, answered])
  if (!scope || !humanId) return <>{fallback}</>
  // A file application (PDF, CAD, FigCraft) has its own host: view only without the edit lease. It reports its
  // status and leave routine like Sheet and Word, and its confirmed saves through onSaved itself.
  const history = (node: ReactNode) => inHistory(node, historyPresence)
  const fileApp = availability?.scope === scope && isCraftFileApp(availability.application) ? availability.application! : null
  // A saved PDF is read without its editor; the pictures of the other files come from theirs.
  if (fileApp && state === "enabled" && readFirst && (!wait || fileApp === "pdfcraft")) return <>{readFirst}</>
  // With Comment a file opens only after someone gives Edit, whatever state its editor is in.
  if (wait && !noEditorHere && !(state === "preview" && isCraftFileApp(application))) return <CraftEditorWait key={scope} state={wait} application={availability?.application ?? application} answered={answered} onAsk={() => setAttempt(n => n + 1)} />
  // With Comment there is no session to open the file in, and a file has no published preview.
  if (!fileApp && state === "preview" && isCraftFileApp(application)) return <FileNeedsEdit label={craftApp(application)!.label} />
  // Say so at once, open no editor, and show what can be had here. The history needs no editor, nor does a restore from it.
  if (!fileApp && noEditorHere) return <>
    <NativeCraftReaderHistory key={`history:${scope}`} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded place={history} mayRestore={state === "enabled" && !wait} onRestored={onSaved} />
    <EditorBrowserNotice key={scope} workspaceId={workspaceId} pageId={pageId} application={known} mayDownload={state === "enabled" && !wait} revision={revision} onStatus={onStatus} />
  </>
  // One surface from the click to the drawn document: the hosts open under it and say when they are done.
  const early = availability?.scope === scope ? availability.early : undefined
  const reportOpening = (next: NativeCraftHostStatus) => { setNoted(next.opening === "noted"); if (!next.opening) setOpened(availability) }
  const surface = (host: ReactNode) => <div data-testid={host && !fileApp ? "native-editor" : undefined} className={editorHidden ? "flex flex-col" : "relative flex min-h-[520px] flex-1 flex-col overflow-hidden"}>
    {host}
    {host && <StaysDrawn />}
    {(state === "loading" || opened !== availability) && !editorHidden && <OpeningSurface key={scope} workspaceId={workspaceId} pageId={pageId} humanId={humanId} preview={!readFirst} text={openingText && !noted} />}
  </div>
  if (state === "loading") return surface(null)
  if (fileApp && (state === "enabled" || state === "readonly" || state === "preview")) return surface(<><DocumentLeaveGuard key={scope} leaveRef={leaveRef} onStayed={onStayed} onAsk={onAsk}>{guard =>
    <FileCraftEditorHost workspaceId={workspaceId} pageId={pageId} humanId={humanId} applicationId={fileApp} fileName={fileName} onSaved={onSaved} onStatus={next => { reportOpening(next); guard.onStatus(next); onStatus?.(next) }} leaveRef={guard.leaveRef} placeHistory={history} earlyOpen={early} openingShown />}
  </DocumentLeaveGuard>{state === "enabled" && asEditMode(<p className="text-xs text-muted-foreground">{FILE_AGENT_NOTE}</p>, "note")}</>)
  // The host's UI and draft journal are remounted for every person and document.
  if (state === "enabled") return surface(<DocumentLeaveGuard key={scope} leaveRef={leaveRef} off={Boolean(prepareLeaveRef)} onStayed={onStayed} onAsk={onAsk}>{guard => <NativeCraftEditorHost workspaceId={workspaceId} pageId={pageId} humanId={humanId} enabled accessChanged={accessChanged} reconnected={reconnected} realtimeChatId={realtimeChatId} agentName={agentName} fileName={fileName} earlyOpen={early} openingShown
      placeHistory={history} placeAgentStart={asEditMode} onStatus={next => { reportOpening(next); guard.onStatus(next); status(next) }} placeLease={placeLease} editorHidden={editorHidden} handBackRef={handBackRef} prepareLeaveRef={prepareLeaveRef} leaveRef={guard.leaveRef} toolbar={toolbar} historyHref={historyHref} />}</DocumentLeaveGuard>)
  if (state === "preview") return <div className="flex min-h-[520px] flex-1 flex-col overflow-hidden">
    <NativeCraftReaderHistory key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded place={history} />
    <NativeCraftPreview key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} revision={revision} />
  </div>
  return <>
    {state === "error" ? <p role="status" className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
      Editing could not be confirmed right now.
      <Button type="button" size="sm" variant="outline" onClick={() => setAttempt(n => n + 1)}>Try again</Button>
    </p> : <p role="status" className="text-sm text-muted-foreground">
      {state === "off" ? appOffText(availability?.app ?? "This application") : state === "readonly" ? "You can read this document but not edit it." : state === "unsupported" ? SERVER_CANNOT_RUN : state === "failed" ? SERVER_FAILED : "Editing is not available here right now."}
    </p>}
    {(state === "readonly" || state === "off") && <NativeCraftReaderHistory key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded place={history} />}
    {fallback}
  </>
}
