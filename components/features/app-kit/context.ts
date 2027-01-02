"use client"

import { createContext, useContext, type ReactNode } from "react"
import type { DashboardCollection, EntryPhotoCopy } from "@/lib/pages/artifact-dashboard"
import type { Decided, Decision, Proposals } from "@/lib/pages/artifact-proposals"
import type { DrawingPreview } from "@/lib/pages/drawing-preview"
import type { FormBlock } from "@/lib/pages/app-kit/check"
import type { AnswersForm } from "@/lib/pages/app-kit/answers"
import type { Draft, Removed, Sent } from "@/lib/pages/app-kit/form"
import type { PhotoProblem, PhotoQueue } from "@/lib/pages/app-kit/photo-queue"
import type { TaskSet } from "@/lib/pages/app-kit/tasks"
import type { AppLanguage, AppWords } from "@/lib/pages/app-kit/language"
import type { AppWriter } from "@/lib/pages/app-kit/values"
import type { VersionFile } from "@/lib/pages/version-files"

/** What this person may do with the data of the App. The server decides again on every request. */
export interface AppKitAccess {
  /** `old` is a person who may fill in forms, on a version that no longer takes them. */
  forms: "open" | "old" | "closed"
  /** What only the latest version takes: deleting rows for good, and a new file in the place of an attached one. */
  remove: boolean
}

/** The access of a person who may write data or not, on the version shown. */
export const accessTo = (canWrite: boolean, shown: number, latest: number, shared: number): AppKitAccess => ({
  forms: !canWrite ? "closed" : shown === latest || shared > 0 && shown === shared ? "open" : "old",
  remove: canWrite && shown === latest,
})

/** Which version readers get. `ask` opens the question of the page around the App, for a person who may share the version shown. */
export interface AppKitSharing { version: number; ask?: () => void }

export type AppData = { state: "loading" | "unavailable" } | { state: "ready"; collections: ReadonlyMap<string, DashboardCollection> }

/** The server does not give this reader the file any more, so it is not asked for again. */
export class FileRefused extends Error {}

/** One copy of a photo the server keeps beside a row. */
export interface PhotoCopy {
  collection: string; document: string; type: string; copy: EntryPhotoCopy
  /** ID of the proposal that has the photo, when the row does not have it yet. */
  proposal?: string
}

/** The same one sent again is saved once, so a repeat must keep the version and the place of the first try. */
export interface AddedFile { version: number; show: { title: string; after?: string } }

/** `clients`: somebody outside the workspace can open the App and sees the change only after an approval. `screen` shows the added file. `model`: what keeps a 3D model from being drawn; it was added as a file to download. */
export type Replaced = { version: number; clients?: boolean; screen?: string; model?: string } | { failed: "content" | "changed" | "large" | "denied" | "full" | "busy" | "unknown" } | { failed: "photo"; why: PhotoProblem }

/** What a member can change in the App. */
export interface AppActions {
  send: (block: FormBlock, draft: Draft, lang: AppLanguage) => Promise<Sent>
  removeEntry: (collection: string, entry: { id: string; version: number }) => Promise<Removed>
  setTask: (block: string, task: string, done: boolean) => Promise<TaskSet>
  replaceFile: (path: string, message: string, file: File, signal: AbortSignal) => Promise<Replaced>
  /** Adds a file to `version` together with a block that shows it, behind the block `after`. */
  addFile: (add: AddedFile, message: string, file: File, signal: AbortSignal) => Promise<Replaced>
  /** Lets clients see a row, or hides it from them; `entry` is the row as the person saw it. */
  showEntry: (collection: string, entry: { id: string; version: number }, shown: boolean) => Promise<"saved" | "changed" | "denied" | "unknown">
  /** The same for all rows of a chart; `digest` names them as the person saw them. */
  showSet: (collection: string, digest: string, shown: boolean) => Promise<"saved" | "changed" | "denied" | "unknown">
  /** Decides about one thing an agent proposed. */
  decide: (proposal: string, decision: Decision) => Promise<Decided>
  /** Photos on their way from this device to the entries. */
  photos: PhotoQueue
  /** Takes one photo from a row for good; `entry` is the row as the person saw it. */
  removePhoto: (collection: string, entry: { id: string; version: number }, sha256: string) => Promise<"saved" | "changed" | "denied" | "unknown">
  /** Reads the live data again; done when it is on screen. */
  refresh: () => Promise<void>
}

/** The forms that keep one set of answers for this person. */
export interface AppAnswers {
  /** IDs of the forms this person may see. */
  forms: readonly string[]
  form: (block: FormBlock) => AnswersForm
}

/**
 * Where an App reads and writes: the one place that knows who is looking at it,
 * a member or a client of a link. Blocks use this and never call the server.
 */
export interface AppSource {
  /** The shared preview already explains that answers cannot be sent. */
  guest?: boolean
  /** The App and its reader. It stays when there is a new version. */
  place: string
  version: number
  /** Changes with everything that can give the same drawing another PDF: a new version, or a new approval for clients. */
  edition: string
  files: readonly VersionFile[]
  data: AppData
  /** What waits for the owner, for those who may read it; null for everybody else. */
  proposals: Proposals | null
  readFile: (file: VersionFile, signal: AbortSignal) => Promise<ArrayBuffer>
  /** Photos are replaced while the App is open: for one that is gone the source also reads the rows again. */
  readPhoto: (photo: PhotoCopy, signal: AbortSignal) => Promise<ArrayBuffer>
  /** How far the PDF of the drawing at this path is; null when there is none for this reader. Its file need not be among `files`. */
  readDrawing: (path: string, signal: AbortSignal) => Promise<DrawingPreview | null>
  /** Opens the PDF with this digest. */
  openDrawing: (path: string, title: string, pdf: string) => void
  /** `title` is what the App calls the file. */
  openFile: (file: VersionFile, title: string) => void
  /** Drawn with the App: the window of an opened file. */
  viewer: ReactNode
  /** Null for a reader who changes nothing here. */
  actions: AppActions | null
  /** Null where the answers of a person are not collected. */
  answers: AppAnswers | null
}

/** What the blocks of an open App read: the data and attached files the server gave this reader, never an address. */
export interface AppKitScope {
  source: AppSource
  files: ReadonlyMap<string, VersionFile>
  /** The language of the App, not of the interface around it. */
  words: AppWords
  lang: AppLanguage
  access: AppKitAccess
  write: AppWriter
  /** The App has a new version; read it. */
  onChanged?: () => void
  sharing?: AppKitSharing
  /** Drawn behind the block with this ID. */
  adding?: { after: string | null; view: ReactNode }
}

/** The App scrolls inside itself, so "near the screen" is measured from there. */
export const scrollerOf = (element: Element) => element.closest(".app-kit-scroll")

const AppKitContext = createContext<AppKitScope | null>(null)
export const AppKitProvider = AppKitContext.Provider
export function useAppKit(): AppKitScope {
  const scope = useContext(AppKitContext)
  if (!scope) throw new Error("App Kit blocks are drawn inside AppKitView")
  return scope
}
