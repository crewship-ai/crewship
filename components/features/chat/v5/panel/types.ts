import type { ReactNode } from "react"
import type { ChatAttachment } from "@/lib/crew-files/origins"

/** The four panels on the right rail, in rail order (⌥1–⌥4). */
export type V5PanelTab = "artifacts" | "work" | "memory" | "files"
export const V5_PANEL_TABS: readonly V5PanelTab[] = ["artifacts", "work", "memory", "files"] as const
export const V5_PANEL_TAB_LABELS: Record<V5PanelTab, string> = { artifacts: "Artifacts", work: "Work", memory: "Memory", files: "Files" }

export function isV5PanelTab(value: unknown): value is V5PanelTab {
  return typeof value === "string" && (V5_PANEL_TABS as readonly string[]).includes(value)
}

/**
 * What a session may remember about its open document (P15): only what can be opened again without the thread, and
 * only ids. A chat file is looked up again among the chat's files.
 */
export type V5RememberedDocument = { kind: "sheet" | "page"; pageId: string } | { kind: "attachment"; attachmentId: string }

export const sameRemembered = (a: V5RememberedDocument | null | undefined, b: V5RememberedDocument | null | undefined) =>
  Boolean(a && b && a.kind === b.kind && (a.kind === "attachment" ? a.attachmentId === (b as typeof a).attachmentId : a.pageId === (b as typeof a).pageId))

/**
 * The document or Sheet opened from the thread. The panel hosts `content` (today's viewer components) and keeps
 * that host mounted for as long as the prop is present: switching tabs, closing the panel or narrowing the window
 * only hides it (P14).
 */
export interface V5PanelDocument {
  /** Stable identity, for example `sheet:<pageId>`. */
  id: string
  /** Accessible name of the document host. */
  title: string
  content: ReactNode
  /** False keeps the host mounted but shows the tab (a Sheet kept alive behind nothing). Default true. */
  visible?: boolean
  /** Nobody opened it now: what covered it went as the person closed the panel. It does not open the panel again. */
  uncovered?: boolean
  /** P5: the document takes the whole width. */
  maximized?: boolean
  onMaximizedChange?: (maximized: boolean) => void
  /** The thread card it was opened from: focus returns there without moving the thread (P15). */
  opener?: Element | null
  /** What the session remembers so the document opens again on return (P15). */
  memory?: V5RememberedDocument
}

/** A crew file chosen with "+" in Files. */
export interface V5PanelFile {
  /** Path as the crew listing returns it (`<crewId>/…`). */
  path: string
  name: string
  size: number
  crewId: string
  /** The server lets this person change the file. */
  canEdit?: boolean
  /** Where it is, in words ("Alex’s files › Test · visible to …"). */
  where?: string
}

export type V5ExecutionProfile = "trusted" | "restricted" | "pending"

export interface V5RightPanelProps {
  sessionId: string | null | undefined
  agentId: string
  agentName: string
  crewName?: string
  executionProfile: V5ExecutionProfile
  open: boolean
  onOpenChange: (open: boolean) => void
  activeTab: V5PanelTab
  onTabChange: (tab: V5PanelTab) => void
  openDocument?: V5PanelDocument | null
  /** Closes the document through today's unsaved-changes check. */
  onCloseDocument: () => void
  onAddFileToMessage: (file: V5PanelFile) => void
  /** A chat attachment picked in Files: it opens as the panel's document, so one editor of it exists and stays mounted. */
  onOpenAttachment?: (att: ChatAttachment, opener: Element | null) => void
  /** A run is going: Work shows a dot. */
  runActive: boolean

  /* Optional, additive. */
  workspaceId?: string | null
  viewerId?: string | null
  /** Shown above Work's lists (decisions waiting for you, the run's plan). */
  workHeader?: ReactNode
  /** Replaces Work's content (an open decision, proposal or issue). */
  workTakeover?: ReactNode
  /** Titles of artifacts the running agent is making: shown as Drafting…. */
  artifactDrafts?: string[]
  /** The server confirmed who can open this chat's artifacts; without it the footer is neutral (PRD ch. 7). */
  artifactAudienceConfirmed?: boolean
}
