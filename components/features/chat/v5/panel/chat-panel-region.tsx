"use client"

import { useCallback, useEffect, useLayoutEffect, useRef, type ReactNode } from "react"

import { apiFetch } from "@/lib/api-fetch"
import { toast } from "@/lib/toast"
import { useDrawerStore, type DrawerTab } from "@/stores/drawer-store"

import { EnsureChatSessionProvider, useAttachmentUpload, type EnsureChatSession } from "../../composer/attachment-zone"
import { fileRoute } from "../../hooks/use-file-editor"
import { useV5PanelMemory, v5PanelMemoryKey } from "./panel-store"
import { isV5PanelTab, sameRemembered, type V5ExecutionProfile, type V5PanelDocument, type V5PanelFile, type V5PanelTab, type V5RememberedDocument, type V5RightPanelProps } from "./types"
import { useV5PanelLayout } from "./use-panel-layout"
import { V5RightPanel } from "./v5-right-panel"

/** The drawer store's tab as a v5 tab: tabs v5 does not have (triggers, team, context) read as Artifacts. */
export function toV5Tab(tab: DrawerTab): V5PanelTab {
  return isV5PanelTab(tab) ? tab : "artifacts"
}

/**
 * The live open/closed state and tab of the v5 panel. They stay in `useDrawerStore`, so what already drives the
 * drawer keeps working under v5: the palette's "Toggle right panel", file previews that open Artifacts, and the
 * thread header's panel switch (`useDrawerStore.getState().toggle()`).
 */
export function useV5PanelState() {
  const open = useDrawerStore(s => s.open)
  const activeTab = toV5Tab(useDrawerStore(s => s.activeTab))
  const onOpenChange = useCallback((next: boolean) => useDrawerStore.getState().setOpen(next), [])
  const setTab = useCallback((tab: V5PanelTab) => useDrawerStore.getState().setActiveTab(tab), [])
  return { open, activeTab, onOpenChange, setTab }
}

/**
 * P15 per person and chat: the last tab and the open document. On entering a session its tab comes back (the panel stays as
 * open or closed as it was) and, once the chat is verified, its remembered document opens again without taking the
 * keyboard. A change of document inside the session is remembered; the render that switches sessions is not.
 */
export function useV5SessionMemory({ sessionKey, document, canRestore, restoreDocument }: {
  /** `v5PanelMemoryKey` of the person and chat; null while it is not known. */
  sessionKey: string | null | undefined
  document: V5PanelDocument | null | undefined
  canRestore: boolean
  restoreDocument: (doc: V5RememberedDocument) => void
}) {
  const remember = useV5PanelMemory(s => s.remember)
  const seen = useRef<string | null | undefined>(undefined)
  const restored = useRef<string | null>(null)
  const docKey = document ? document.id : null
  const onScreen = useDrawerStore(s => s.open && ["files", "artifacts"].includes(toV5Tab(s.activeTab))) && document?.visible !== false
  // Subscribe after overlay entry closed the drawer. Session changes detach the
  // old listener before the next layout effects run, so entry is never a Close.
  useLayoutEffect(() => {
    if (!sessionKey) return
    const memory = useV5PanelMemory.getState().sessions[sessionKey]
    if (memory?.tab) useDrawerStore.setState({ activeTab: memory.tab })
    return useDrawerStore.subscribe((next, prev) => {
      const hides = next.activeTab !== prev.activeTab && (next.activeTab === "work" || next.activeTab === "memory")
      const memory = useV5PanelMemory.getState()
      const doc = memory.sessions[sessionKey]?.document
      if (prev.open && !next.open) memory.close(sessionKey, doc && doc.kind !== "attachment" ? doc.pageId : undefined)
      else if (hides) remember(sessionKey, { document: null })
    })
  }, [sessionKey, remember])

  useEffect(() => {
    const entering = seen.current !== sessionKey
    seen.current = sessionKey
    if (!sessionKey) return
    if (entering) {
      restored.current = null
      return
    }
    // A missing viewer or invisible placeholder during loading is not a close.
    if (!onScreen || !document) return
    const tab = toV5Tab(useDrawerStore.getState().activeTab)
    const memory = document.memory
    remember(sessionKey, { document: memory ?? null, tab })
    if (memory && memory.kind !== "attachment") useV5PanelMemory.getState().reopen(sessionKey, memory.pageId)
  }, [sessionKey, docKey, onScreen, remember]) // eslint-disable-line react-hooks/exhaustive-deps -- memory follows the document identity

  useEffect(() => {
    if (!sessionKey || !canRestore || restored.current === sessionKey) return
    restored.current = sessionKey
    const memory = useV5PanelMemory.getState().sessions[sessionKey]
    if (memory?.document && !document && memory.tab !== "work" && memory.tab !== "memory") restoreDocument(memory.document)
  }, [sessionKey, canRestore]) // eslint-disable-line react-hooks/exhaustive-deps -- once per session, when it can open

  return useCallback((tab: V5PanelTab) => { if (sessionKey) remember(sessionKey, { tab }) }, [sessionKey, remember])
}

export interface V5ChatPanelRegionProps {
  sessionId: string | null | undefined
  agentId: string
  agentName: string
  crewName?: string
  executionProfile: V5ExecutionProfile
  workspaceId: string | null
  viewerId: string | null
  runActive: boolean
  openDocument: V5PanelDocument | null
  onCloseDocument: () => void
  onOpenAttachment?: V5RightPanelProps["onOpenAttachment"]
  /** Opens a remembered document again, without taking the keyboard. */
  restoreDocument: (doc: V5RememberedDocument) => void
  /** The chat can open a document now (verified, trusted, not a phone). */
  canRestoreDocument: boolean
  /** Creates the chat row first when the chat is still a draft, as the composer does before an upload. */
  ensureSessionForUpload?: EnsureChatSession
  workHeader?: ReactNode
  workTakeover?: ReactNode
  /** Artifacts the running agent is creating (`artifactDraftsOf`): Drafting… in Artifacts. */
  artifactDrafts?: string[]
  /** The server confirmed who can open this chat's artifacts (the crew footer); absent, the footer stays neutral. */
  artifactAudienceConfirmed?: boolean
}

/** The right side of ChatPanel under `design === "v5"`: state, memory and the "+" of Files around V5RightPanel. */
export function V5ChatPanelRegion(props: V5ChatPanelRegionProps) {
  const ensure = props.ensureSessionForUpload
  if (ensure) return <EnsureChatSessionProvider ensureSession={ensure}><Region {...props} /></EnsureChatSessionProvider>
  return <Region {...props} />
}

/**
 * Over the thread (tablet, phone) the panel never opens by itself when a chat is entered: the thread shows first and
 * the panel opens on the person's action (rail, header button, a card). The drawer store's open state comes from the
 * desktop (and defaults to open), so it is closed on entry. `entering` keeps it closed in the very first render too,
 * so the panel does not flash open or take the keyboard before the store has caught up.
 */
export function useV5OverlayEntry(sessionId: string | null | undefined, overlay: boolean): boolean {
  const key = sessionId ?? ""
  const entered = useRef<string | null>(null)
  const entering = overlay && entered.current !== key
  useLayoutEffect(() => {
    if (entered.current === key) return
    entered.current = key
    if (overlay && useDrawerStore.getState().open) useDrawerStore.getState().setOpen(false)
  }, [key]) // eslint-disable-line react-hooks/exhaustive-deps -- only entering a chat closes it, not a resize
  return entering
}

function Region({ sessionId, agentId, agentName, crewName, executionProfile, workspaceId, viewerId, runActive, openDocument, onCloseDocument, onOpenAttachment, restoreDocument, canRestoreDocument, workHeader, workTakeover, artifactDrafts, artifactAudienceConfirmed }: V5ChatPanelRegionProps) {
  const { open, activeTab, onOpenChange, setTab } = useV5PanelState()
  const overlay = useV5PanelLayout() !== "desktop"
  const entering = useV5OverlayEntry(sessionId, overlay)
  const sessionKey = v5PanelMemoryKey({ userId: viewerId, workspaceId, agentId, sessionId })
  // A remembered document opened again on entry is not the person opening it: over the thread it stays closed.
  const restoring = useRef<{ sessionKey: string | null; doc: V5RememberedDocument } | null>(null)
  const restore = useCallback((doc: V5RememberedDocument) => {
    restoring.current = { sessionKey, doc }
    restoreDocument(doc)
  }, [sessionKey, restoreDocument])
  const rememberTab = useV5SessionMemory({ sessionKey, document: openDocument, canRestore: canRestoreDocument, restoreDocument: restore })
  const onTabChange = useCallback((tab: V5PanelTab) => { setTab(tab); rememberTab(tab) }, [setTab, rememberTab])

  // A document opened from the thread opens the panel on a tab that shows it.
  const docId = openDocument && openDocument.visible !== false ? openDocument.id : null
  useEffect(() => {
    if (restoring.current?.sessionKey !== sessionKey) restoring.current = null
    if (!docId) return
    // A temporary gap in the viewer can deliver the same restoration again.
    if (sameRemembered(restoring.current?.doc, openDocument?.memory)) {
      if (overlay || !sessionKey || !useV5PanelMemory.getState().sessions[sessionKey]?.document) return
    } else {
      restoring.current = null
    }
    const state = useDrawerStore.getState()
    if (!state.open && openDocument?.uncovered) return
    if (!state.open) state.setOpen(true)
    if (toV5Tab(state.activeTab) !== "artifacts" && toV5Tab(state.activeTab) !== "files") state.setActiveTab("artifacts")
  }, [sessionKey, docId]) // eslint-disable-line react-hooks/exhaustive-deps -- evaluate layout on delivery, never reopen on resize

  const { upload } = useAttachmentUpload(agentId, sessionId ?? "")
  const onAddFileToMessage = useCallback(async (file: V5PanelFile) => {
    if (!workspaceId) return
    try {
      const response = await apiFetch(fileRoute({ kind: "crew", crewId: file.crewId }, agentId, "download", workspaceId, file.path))
      if (!response.ok) throw new Error(String(response.status))
      const blob = await response.blob()
      // The upload queue reports readiness or refusal on the attachment chip.
      await upload([new File([blob], file.name, { type: blob.type || "application/octet-stream" })], "picker")
    } catch {
      toast.error(`${file.name} could not be added to your message.`)
    }
  }, [agentId, workspaceId, upload])

  return <V5RightPanel sessionId={sessionId} agentId={agentId} agentName={agentName} crewName={crewName} executionProfile={executionProfile}
    open={open && !entering} onOpenChange={onOpenChange} activeTab={activeTab} onTabChange={onTabChange} openDocument={openDocument} onCloseDocument={onCloseDocument} onOpenAttachment={onOpenAttachment}
    onAddFileToMessage={file => void onAddFileToMessage(file)} runActive={runActive} workspaceId={workspaceId} viewerId={viewerId}
    workHeader={workHeader} workTakeover={workTakeover} artifactDrafts={artifactDrafts} artifactAudienceConfirmed={artifactAudienceConfirmed} />
}
