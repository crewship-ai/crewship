"use client"

import * as React from "react"
import { createPortal } from "react-dom"
import { Pencil } from "lucide-react"
import { useSessionSafe } from "@/hooks/use-auth"
import { useDocumentViewerRead, type SavedDocumentBody } from "@/hooks/use-document-viewer-read"
import { DocumentReadonly } from "@/components/features/pages/document-readonly/document-readonly"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import type { LeaseEdit, PlaceLease } from "@/components/features/pages/native-craft-lease-bar"
import type { CraftStatusMenuItem } from "@/components/features/pages/craft-status-bar"
import { Button } from "@/components/ui/button"
import { ArtifactHeader, useArtifactFrame, useFrameMenu, type FrameAction } from "../../frame"
import { ArtifactNativeEditor, type NativeAvailability } from "../../native-editor"
import type { LibraryItem } from "../../library-items"
import { craftApp, isCraftFileApp } from "@/lib/mooring/craft-apps"
import { hasReadableView, ReadableDocument } from "@/components/features/crew-files/readable-document"
import { CoverNotice, coverText, useReadCover } from "@/components/features/crew-files/use-read-cover"
import type { CraftEditorWaitState } from "@/components/features/pages/craft-editor-wait"

/**
 * Word and Sheet (the Craft family) inside the ArtifactFrame, Harbor 2 v87:
 * the lock lives in the status chip and its popover, a free file's Edit in the
 * header; history is a drawer
 * tab; the agent is the drawer's Edit mode; the header names the file and
 * its version. The native editor's own ribbon and grid run inside its isolated
 * frame and stay where they are: they are the "tools" area.
 *
 * Presentation only. The lease, save and admission logic stay in the editor
 * host; this file decides only where its controls render.
 */

/**
 * The status popover's lock controls: a target the popover mounts while it is
 * open, and the host's `placeLease` that renders into it. Closed, the controls
 * are not in the page at all; the chip still says who holds the lock.
 */
export function useCraftLeaseTarget() {
  const [target, setTarget] = React.useState<HTMLElement | null>(null)
  const place = React.useCallback<PlaceLease>((controls, edit, menu) => <>
    {target && createPortal(controls, target)}
    {edit && <CraftEdit edit={edit} />}
    <CraftFileMenu menu={menu} />
  </>, [target])
  const statusActions = <div ref={setTarget} data-craft-lock className="w-full" />
  return { statusActions, place }
}

/** The free document's Edit, in the header itself: a person who may edit never has to find it behind the status. The narrowest row has it first in the menu. */
function CraftEdit({ edit }: { edit: LeaseEdit }) {
  const least = useArtifactFrame()?.headerRoom === "least"
  useFrameMenu("craft-edit", least && !edit.disabled ? [{ id: "edit", label: edit.label, icon: Pencil, onSelect: edit.onEdit }] : [])
  return <ArtifactHeader place="tools">
    <Button type="button" size="sm" variant="outline" data-craft-edit title={edit.hint} disabled={edit.disabled} onClick={edit.onEdit} className="coarse:min-h-[44px]"><Pencil aria-hidden />{edit.label}</Button>
  </ArtifactHeader>
}

/** The file's own actions (download, publish) in the header's one menu. */
function CraftFileMenu({ menu }: { menu: CraftStatusMenuItem[] }) {
  const actions: FrameAction[] = []
  let separated = false
  for (const item of menu) {
    if (item.separator) { separated = actions.length > 0; continue }
    actions.push({ id: `file-${item.key}`, label: item.label, detail: item.detail, separated, ...(item.disabled ? { disabledReason: item.detail ?? "Not available right now" } : {}),
      onSelect: () => item.href ? void window.open(item.href, "_blank", "noopener,noreferrer") : item.onSelect?.() })
    separated = false
  }
  useFrameMenu("craft-file", actions)
  return null
}

/** The popover's foot: the one rule of a Craft file. */
export const CRAFT_LOCK_RULE = "One editor at a time. The lock is a server lease and ends when the tab closes."

/** "v3" for the version the editor shows; nothing until the server named one. */
export const versionLabel = (version?: string) => version && /^\d+$/.test(version) ? `v${version}` : null

/** The saved version the editor shows, in the header; it opens the History drawer when the body mounted one. */
export function CraftVersion({ version, history }: { version?: string; history: boolean }) {
  const frame = useArtifactFrame()
  const shown = versionLabel(version)
  useFrameMenu("craft", [], { history: Boolean(shown) && history })
  if (!shown) return null
  const content = <><span className="font-mono text-xs">{shown}</span><span className="hidden text-xs @4xl/bar:inline">Latest</span></>
  const className = "inline-flex h-[30px] items-center gap-1.5 rounded-[var(--radius-row)] px-2 text-muted-foreground coarse:min-h-[44px]"
  return <ArtifactHeader place="version">
    {history && frame
      ? <button type="button" data-craft-version aria-label={`${shown}, latest. Version history`} title="Version history" onClick={() => frame.openDrawer("history")} className={`${className} hover:bg-accent hover:text-foreground`}>{content}</button>
      : <span data-craft-version className={className}>{content}</span>}
  </ArtifactHeader>
}

/** Mounted inside the History section: tells the body that the drawer has a History tab to open. */
function HistoryPresence({ onChange }: { onChange: (present: boolean) => void }) {
  React.useEffect(() => { onChange(true); return () => onChange(false) }, [onChange])
  return null
}

/**
 * A Word on a phone, while this person is not editing it: the saved version as
 * reflowed text (the same current-version read the library preview uses). It
 * opens no editor surface and writes nothing; editing starts from the popover.
 * While a newer version loads, the text already on screen stays, so the reader
 * keeps their place. Any answer but a new text (access ended, a failed read)
 * replaces it, and another person or document never sees it. A Word file has no
 * such text, only its own format: `onNoText` then lets the body show the editor.
 * A read that failed is not that: it offers another try, and the editor only by choice.
 */
function WordReader({ workspaceId, item, version, onNoText }: { workspaceId: string; item: LibraryItem; version?: string; onNoText: () => void }) {
  const userId = useSessionSafe()?.data?.user?.id ?? null
  const target = React.useMemo(() => item.pageId ? { workspaceId, pageId: item.pageId, type: "document" as const, mode: "latest" as const } : null, [workspaceId, item.pageId])
  const { read, refresh } = useDocumentViewerRead({ workspaceId, chatId: "artifacts-library", currentUserId: userId, activationKey: `library:${item.slug}:phone:${version ?? ""}`, target, enabled: target !== null })
  const scope = JSON.stringify([userId, workspaceId, item.pageId])
  const shown = React.useRef<{ scope: string; content: SavedDocumentBody } | null>(null)
  if (read.status === "ready") shown.current = { scope, content: read.content }
  else if (read.status !== "loading" || shown.current?.scope !== scope) shown.current = null
  const content = shown.current?.content
  const known = userId !== null && target !== null
  const noText = known && read.status === "unavailable" && read.noDocument === true
  const failed = known && !noText && (read.status === "unavailable" || read.status === "error")
  React.useEffect(() => { if (noText) onNoText() }, [noText, onNoText])
  if (!content && (read.status === "loading" || noText)) return <div aria-busy="true" className="m-3 h-40 animate-pulse rounded-card border bg-muted/40" />
  if (!content && failed) return <div role="alert" className="m-3 grid justify-items-start gap-3 rounded-card border border-dashed p-4 text-sm">
    <p>The saved text could not be loaded. Nothing in the document changed.</p>
    <div className="flex flex-wrap gap-2">
      <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={refresh}>Try again</Button>
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={onNoText}>Open the full page view</Button>
    </div>
  </div>
  if (!content) return <p role="status" className="m-3 rounded-card border border-dashed p-4 text-sm text-muted-foreground">
    You can&apos;t read this document.
  </p>
  return <div data-craft-reader aria-busy={read.status === "loading"} className="px-4 pb-6 pt-4 text-base leading-relaxed">
    <DocumentReadonly schema={content.schema} content={content.content} accessibleLabel={`${item.name}, saved version`} />
  </div>
}

/**
 * A PDF, a drawing, a design or a presentation on a phone: its last saved version, as wide as the screen. The
 * editor's own panels leave it a small part of a narrow one, so it opens on Edit. The header of a phone has no
 * room for tools, so Edit is above the document. After Edit it stays over the editor until that has drawn, and
 * `opening` stands in place of Edit.
 */
function FileReader({ workspaceId, item, pageId, applicationId, revision, version, onVersion, onEdit, onUnavailable, covering, opening }: { workspaceId: string; item: LibraryItem; pageId: string; applicationId: string; revision?: string
  version?: string; onVersion: (version?: string) => void; onEdit: () => void; onUnavailable: () => void; covering: boolean; opening?: React.ReactNode }) {
  return <div data-craft-file-reader className={covering ? "absolute inset-0 z-20 flex flex-col bg-background" : "flex min-h-0 flex-1 flex-col"}>
    <div className="flex shrink-0 items-center justify-between gap-2 border-b px-3 py-1.5 coarse:min-h-[57px]">
      {covering ? opening : <>
        <span className="text-xs text-muted-foreground">{version ? `Saved version ${version}` : ""}</span>
        <Button type="button" size="sm" variant="outline" onClick={onEdit} className="coarse:min-h-[44px]"><Pencil aria-hidden />Edit</Button>
      </>}
    </div>
    <ReadableDocument key={pageId} workspaceId={workspaceId} pageId={pageId} applicationId={applicationId} name={item.name} revision={revision} onVersion={onVersion} onUnavailable={onUnavailable} />
  </div>
}

/** Stands where the editor would be while the file is read: the body shows the document only where this person's answer allows it. */
function ReadingAllowed({ onChange }: { onChange: (allowed: boolean) => void }) {
  React.useLayoutEffect(() => { onChange(true); return () => onChange(false) }, [onChange])
  return null
}

export interface CraftBodyProps {
  workspaceId: string
  item: LibraryItem
  /** The host's last report; drives the phone reader and the version shown. */
  craft: NativeCraftHostStatus | null
  onStatus: (status: NativeCraftHostStatus) => void
  onAvailability: (state: NativeAvailability) => void
  placeLease: PlaceLease
  /** From presence: changes with the version this person may see. */
  revision?: string
  /** Shown when the editor is not confirmed (the saved Word preview). */
  fallback: React.ReactNode
}

/** The stage of a native Word or Sheet. */
export function CraftBody({ workspaceId, item, craft, onStatus, onAvailability, placeLease, revision, fallback }: CraftBodyProps) {
  const frame = useArtifactFrame()
  const kind = item.kind === "sheet" ? "sheet" : "word"
  const [history, setHistory] = React.useState(false)
  // The page whose reflowed text is not there to read.
  const [textless, setTextless] = React.useState<string | null>(null)
  const pageId = item.pageId ?? null
  const onNoText = React.useCallback(() => setTextless(pageId), [pageId])
  // A phone reads a Word reflowed; the editor surface appears once this person holds the lock, or at once, read-only, when there is no text.
  // Changes not saved yet are only in the editor, so the saved text never covers them.
  const reading = textless !== pageId && kind === "word" && frame?.layout === "phone" && craft?.ready === true && !craft.editing && !craft.dirty
  // A phone reads a file first. Settled once this person's editor may open: turning the phone or narrowing the window
  // later never closes an editor, nor opens one over what is being read.
  const phone = frame?.layout === "phone"
  const [settled, setSettled] = React.useState<{ pageId: string | null; reading: boolean; covered?: boolean }>()
  const readsFile = item.craftApp !== undefined && hasReadableView(item.craftApp) && (settled?.pageId === pageId ? settled.reading : phone)
  const [mayRead, setMayRead] = React.useState(false)
  const [readVersion, setReadVersion] = React.useState<string>()
  const cover = useReadCover(craft, readVersion)
  // A cover belongs to the document it was asked for, never to the next one.
  const covering = cover.covering && settled?.pageId === pageId && settled.covered === true
  const available = (state: NativeAvailability, wait?: CraftEditorWaitState) => {
    cover.onAvailability(state, wait)
    if (state === "enabled") setSettled(now => now?.pageId === pageId ? now : { pageId, reading: phone })
    onAvailability(state)
  }
  const openEditor = (keep: boolean) => { setSettled({ pageId, reading: false, covered: keep }); if (keep) cover.start(); else cover.end() }
  const label = craftApp(item.craftApp)?.label ?? "the editor"
  return <div data-craft-body={kind} data-craft-reading={reading ? "" : undefined} className="relative flex min-h-0 flex-1 flex-col">
    {(readsFile && mayRead || covering) && <FileReader key={pageId} workspaceId={workspaceId} item={item} pageId={item.pageId!} applicationId={item.craftApp!} revision={revision} version={readVersion} onVersion={setReadVersion}
      onEdit={() => openEditor(Boolean(readVersion))} onUnavailable={() => openEditor(false)} covering={covering}
      opening={cover.waits || cover.stuck ? <CoverNotice cover={cover} application={item.craftApp} label={label} /> : <p role="status" className="text-xs text-muted-foreground">{coverText(cover, label, craft)}</p>} />}
    {reading && <WordReader workspaceId={workspaceId} item={item} version={craft?.version} onNoText={onNoText} />}
    {/* Under the cover nothing of the editor is seen, so the keyboard and a screen reader don't reach it either. */}
    <div inert={covering} aria-hidden={covering || undefined} data-craft-editor className="contents">
    <ArtifactNativeEditor workspaceId={workspaceId} pageId={item.pageId!} onStatus={onStatus} onAvailability={available} onSaved={cover.onSaved} readFirst={readsFile ? <ReadingAllowed onChange={setMayRead} /> : undefined}
      placeLease={placeLease} revision={revision} application={item.craftApp} fileName={isCraftFileApp(item.craftApp) ? item.name : undefined} editorHidden={reading} fallback={fallback} historyPresence={<HistoryPresence onChange={setHistory} />} />
    </div>
    <CraftVersion version={craft?.ready ? craft.version : undefined} history={history} />
  </div>
}
