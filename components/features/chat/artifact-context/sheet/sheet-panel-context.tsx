"use client"
import type { NativeCraftHandBack } from "@/components/features/pages/native-craft-editor-host"
import { createContext, useContext, type ReactNode } from "react"

/**
 * What a Sheet card may ask of the chat's side pane. Absent (null) where there
 * is no side pane for a Sheet, for instance on a phone: the card then links to
 * the whole page instead.
 */
/** The chat file a Sheet in the panel was opened from (the chat's Files): its own downloads and Share as artifact. */
export interface SheetChatFile {
  chatId: string
  attachmentId: string
  filename: string
  agentId: string
  /** A version was saved after the upload: the original upload is then a separate download. */
  edited?: boolean
}

export interface SheetPanelValue {
  /** Opens this Sheet in the side pane, replacing what was shown there. */
  open(pageId: string): void
  /** The agent changed this Sheet in the live turn; the pane opens once per Sheet and conversation, never again after it was closed. */
  noteChanged(pageId: string): void
  /** Opened while the Sheet in the pane was still closing: it opens as soon as that has closed. */
  openingPageId?: string | null
  /** The Sheet shown now, if any. */
  activePageId: string | null
  /** The Sheet the person edits beside this chat, if any. */
  editingPageId?: string | null
  /** The chat beside the panel, once it is on the server: a Sheet made here belongs to it. */
  chatId?: string | null
  /** The Sheet mounted in the side pane, shown or not: the one editor of that Sheet in this tab. */
  mountedPageId?: string | null
  /**
   * P2a: a workbook opened from this chat's Files opens here, as the realtime Sheet the composer uses (the
   * person's own private chat, behind its flag). Elsewhere Files keeps its own single-editor document.
   */
  realtimeFiles?: boolean
  /** Opens the Sheet of a chat file in the side pane (or shows it, when it is there already). */
  openFile?(pageId: string, file: SheetChatFile): void | Promise<"close" | "superseded">
  /** Opens a document that is not a Sheet (Word, PDF, CAD, FigCraft, Presentation) beside the chat. */
  openDocument?(pageId: string): void
  /** An attachment opened here resolved to this page. Later versions belong to the same editor. */
  rememberAttachment?(attachmentId: string, pageId: string): void
  /** The agent made or changed that document in the live turn: opens it once per document and conversation, only into an empty panel. */
  noteDocument?(pageId: string): void
  /** The agent made or changed that App in the live turn: opens it by the same rule as noteDocument. */
  noteProject?(slug: string, source?: string): void
  /** Whether something may open beside the chat by itself now. The panel must still be empty after any asynchronous copy. */
  mayOpenByItself?(): boolean
  /** Hands editing of that Sheet back, so the agent may change it. */
  handBack?(): Promise<NativeCraftHandBack | undefined>
}

/** Where no Sheet opens beside the chat (a phone): picking a Sheet for the next message instead. */
export interface SheetPickValue {
  choose(pageId: string): void
  chosenPageId: string | null
}

const SheetPanelContext = createContext<SheetPanelValue | null>(null)
const SheetPickContext = createContext<SheetPickValue | null>(null)
// Separate from the panel: a phone has cards but no side pane. It is also what
// turns Sheet cards on; they do not depend on the artifact projects build flag.
const SheetCardsContext = createContext<string | null>(null)

export function SheetPanelProvider({ value, workspaceId = null, pick = null, children }: { value: SheetPanelValue | null
  /** Picking a Sheet for the next message, where there is no side pane. */
  pick?: SheetPickValue | null
  /** The workspace whose Sheets the cards of this chat read; absent, no Sheet card shows. */
  workspaceId?: string | null
  children: ReactNode }) {
  return <SheetCardsContext.Provider value={workspaceId}>
    <SheetPanelContext.Provider value={value}><SheetPickContext.Provider value={pick}>{children}</SheetPickContext.Provider></SheetPanelContext.Provider>
  </SheetCardsContext.Provider>
}

/** The workspace of the Sheet cards in this chat; null where a chat shows none. */
export function useSheetCardsWorkspace(): string | null {
  return useContext(SheetCardsContext)
}

export function useSheetPick(): SheetPickValue | null {
  return useContext(SheetPickContext)
}

export function useSheetPanel(): SheetPanelValue | null {
  return useContext(SheetPanelContext)
}
