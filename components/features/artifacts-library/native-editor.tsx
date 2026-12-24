"use client"

import { useEffect, useRef, useState, type MutableRefObject, type ReactNode } from "react"
import { History } from "lucide-react"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"
import { verifyNativeReadLoss } from "@/lib/mooring/native-read-loss"
import { appOffText, nativeAppOff } from "@/lib/mooring/native-app-off"
import { NativeCraftEditorHost, type NativeCraftHandBack, type NativeCraftHostStatus, type NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"
import type { PlaceLease } from "@/components/features/pages/native-craft-lease-bar"
import { NativeCraftPreview } from "@/components/features/pages/native-craft-preview"
import { FileCraftEditorHost } from "@/components/features/pages/file-craft-editor-host"
import { DocumentLeaveGuard } from "@/components/features/pages/document-leave-guard"
import { FileNeedsEdit } from "@/components/features/pages/file-needs-edit"
import { craftApp, isCraftFileApp } from "@/lib/mooring/craft-apps"
import { NativeCraftReaderHistory } from "@/components/features/pages/native-craft-reader-history"
import { ArtifactAgentMode, ArtifactAgentNote, ArtifactDrawerSection, useArtifactFrame } from "./frame"

/** History lives in the frame's drawer, never as a row above the editor (#5132). */
const inHistory = (node: ReactNode, presence?: ReactNode) => <ArtifactDrawerSection tab="history" label="History" icon={History}>{presence}{node}</ArtifactDrawerSection>
/**
 * The Craft agent task is the Edit mode of the Agent drawer, mounted only once
 * the server admits agents. Its form (and the agent directory it reads) mounts
 * the first time the Agent tab opens, never just because the artifact opened.
 */
const asEditMode = (form: ReactNode, kind?: "note") => kind === "note" ? <ArtifactAgentNote>{form}</ArtifactAgentNote> : <ArtifactAgentMode mode="edit"><OnceAgentOpened>{form}</OnceAgentOpened></ArtifactAgentMode>

function OnceAgentOpened({ children }: { children: ReactNode }) {
  const frame = useArtifactFrame()
  const [seen, setSeen] = useState(false)
  const opened = frame === null || frame.drawerTab === "agent"
  useEffect(() => { if (opened) setSeen(true) }, [opened])
  return seen || opened ? <>{children}</> : null
}

/** A file editor (PDF, CAD, FigCraft, presentation) shows no proposals yet, so its Agent panel says where an agent can change the file. */
const FILE_AGENT_NOTE = "An agent can’t edit this file from here yet. To have an agent change it, open the file in a private chat and turn on Allow agent edits if it is available."

type State = "loading" | "enabled" | "preview" | "readonly" | "off" | "disabled" | "error"


/**
 * A native Word or Sheet opens inside its Artifacts detail: the same
 * single-editor host /pages/craft/editor mounts; its lock controls (who edits
 * now, ask for the handoff) sit in the frame's status popover. The server's availability answer decides, exactly
 * as on that route; without a confirmed editor or preview the detail keeps
 * what it showed before (`fallback`) under a notice that says why, and
 * nothing is opened or written. An unconfirmed answer can be asked again.
 */
export type NativeAvailability = Exclude<State, "off">

export function ArtifactNativeEditor({ workspaceId, pageId, fallback, onStatus, onSaved, onAvailability, placeLease, editorHidden, historyPresence, handBackRef, prepareLeaveRef, leaveRef, toolbar, historyHref, realtimeChatId, agentName, agentActive, fileName, revision, application, readFirst }: { workspaceId: string; pageId: string; fallback: ReactNode
  /** The file's own name (a chat attachment), shown by the editor when the stored document carries none. For a file application, the name of a download. */
  fileName?: string
  /** The document's Craft application as the library lists it: the availability answer leaves it out for a person with Comment. */
  application?: string
  /** A file application's document to read, shown to a person who may edit it instead of the editor, which then does not open. */
  readFirst?: ReactNode
  /** From presence: a newer version is there, so a read-only preview reads it now. */
  revision?: string
  /** The chat's agent, as a realtime Sheet's conflict notice names it. */
  agentName?: string
  /** A realtime Sheet: the chat's agent is running a turn that was given this Sheet. */
  agentActive?: boolean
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
  prepareLeaveRef?: MutableRefObject<(() => Promise<boolean>) | null>
  /** Filled by the host with its leave routine, answering what leaving came to (saved, released, kept). */
  leaveRef?: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null>
  /** The server's availability answer (editor, preview, read-only…). */
  onAvailability?: (state: NativeAvailability) => void }) {
  const session = useSessionSafe()
  // Sheet and Word report a confirmed save as a new savedVersion in their status.
  const lastSaved = useRef<string | undefined>(undefined)
  const status = (next: NativeCraftHostStatus) => {
    onStatus?.(next)
    if (next.savedVersion && next.savedVersion !== lastSaved.current) { lastSaved.current = next.savedVersion; onSaved?.(next.savedVersion) }
  }
  const humanId = session.status === "authenticated" ? session.data?.user?.id ?? null : null
  const scope = humanId ? JSON.stringify([humanId, workspaceId, pageId]) : null
  const [availability, setAvailability] = useState<{ scope: string; state: State; app?: string; application?: string }>()
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    if (!scope) return
    const abort = new AbortController()
    // Anything short of the editor may mean this person lost native read, but
    // says neither way: a draft left here is erased only on proof.
    const proveReadLoss = () => { if (humanId) void verifyNativeReadLoss({ human: humanId, workspace: workspaceId, page: pageId }).catch(() => {}) }
    setAvailability({ scope, state: "loading" })
    const request = `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/availability?${new URLSearchParams({ workspace_id: workspaceId })}`
    void apiFetch(request, { signal: abort.signal, cache: "no-store", redirect: "error" }).then(async response => {
      if (!response.ok) throw Error("native_availability_unconfirmed")
      const value: unknown = await response.json()
      const fields = value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {}
      const off = nativeAppOff(fields)
      const state: State = off ? "off" : fields.enabled === true && fields.can_edit === true ? "enabled" : fields.preview_enabled === true ? "preview" : fields.enabled === true ? "readonly" : "disabled"
      if (abort.signal.aborted) return
      setAvailability({ scope, state, app: off ?? undefined, application: typeof fields.application === "string" ? fields.application : undefined })
      if (state !== "enabled") proveReadLoss()
    }).catch(() => { if (!abort.signal.aborted) { setAvailability({ scope, state: "error" }); proveReadLoss() } })
    return () => abort.abort()
  }, [scope, humanId, workspaceId, pageId, attempt])

  // A previous person's or document's answer never authorizes this render.
  const state = availability?.scope === scope ? availability.state : "loading"
  // The frame treats an application turned off like any read-only answer.
  const reported: NativeAvailability = state === "off" ? "readonly" : state
  useEffect(() => { onAvailability?.(reported) }, [reported]) // eslint-disable-line react-hooks/exhaustive-deps -- report each answer once
  if (!scope || !humanId) return <>{fallback}</>
  if (state === "loading") return <p role="status" className="p-4 text-sm text-muted-foreground">Connecting…</p>
  // A file application (PDF, CAD, FigCraft) has its own host: view only without the edit lease. It reports its
  // status and leave routine like Sheet and Word, and its confirmed saves through onSaved itself.
  const history = (node: ReactNode) => inHistory(node, historyPresence)
  const fileApp = availability?.scope === scope && isCraftFileApp(availability.application) ? availability.application! : null
  if (fileApp && state === "enabled" && readFirst) return <>{readFirst}</>
  if (fileApp && (state === "enabled" || state === "readonly" || state === "preview")) return <><DocumentLeaveGuard key={scope} leaveRef={leaveRef}>{guard =>
    <FileCraftEditorHost workspaceId={workspaceId} pageId={pageId} applicationId={fileApp} fileName={fileName} onSaved={onSaved} onStatus={next => { guard.onStatus(next); onStatus?.(next) }} leaveRef={guard.leaveRef} placeHistory={history} />}
  </DocumentLeaveGuard>{state === "enabled" && asEditMode(<p className="text-xs text-muted-foreground">{FILE_AGENT_NOTE}</p>, "note")}</>
  // With Comment there is no session to open the file in, and a file has no published preview.
  if (state === "preview" && isCraftFileApp(application)) return <FileNeedsEdit label={craftApp(application)!.label} />
  // The host's UI and draft journal are remounted for every person and document.
  if (state === "enabled") return <div data-testid="native-editor" className={editorHidden ? "flex flex-col" : "flex min-h-[520px] flex-1 flex-col overflow-hidden"}>
    <DocumentLeaveGuard key={scope} leaveRef={leaveRef} off={Boolean(prepareLeaveRef)}>{guard => <NativeCraftEditorHost workspaceId={workspaceId} pageId={pageId} humanId={humanId} enabled realtimeChatId={realtimeChatId} agentName={agentName} agentActive={agentActive} fileName={fileName}
      placeHistory={history} placeAgentStart={asEditMode} onStatus={next => { guard.onStatus(next); status(next) }} placeLease={placeLease} editorHidden={editorHidden} handBackRef={handBackRef} prepareLeaveRef={prepareLeaveRef} leaveRef={guard.leaveRef} toolbar={toolbar} historyHref={historyHref} />}</DocumentLeaveGuard>
  </div>
  if (state === "preview") return <div className="flex min-h-[520px] flex-1 flex-col overflow-hidden">
    <NativeCraftReaderHistory key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded place={history} />
    <NativeCraftPreview key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} revision={revision} />
  </div>
  return <>
    {state === "error" ? <p role="status" className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
      Editing could not be confirmed right now.
      <Button type="button" size="sm" variant="outline" onClick={() => setAttempt(n => n + 1)}>Try again</Button>
    </p> : <p role="status" className="text-sm text-muted-foreground">
      {state === "off" ? appOffText(availability?.app ?? "This application") : state === "readonly" ? "You can read this document but not edit it." : "Editing is not available here right now."}
    </p>}
    {(state === "readonly" || state === "off") && <NativeCraftReaderHistory key={scope} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded place={history} />}
    {fallback}
  </>
}
