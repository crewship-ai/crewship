"use client"

import { DocumentOnScreen, KeepDrawn, UNSEEN_OPACITY } from "../../artifact-context/open-document"
import { FileWorkspace } from "../../files/file-workspace"
import { leaveFileEdits } from "../../files/file-edits"
import { useSheetPanel } from "../../artifact-context/sheet/sheet-panel-context"
import { isWorkbookName } from "../../artifact-context/sheet/workbook-file"
import { opensAsChatDocument } from "@/lib/crew-files/chat-document"
import dynamic from "next/dynamic"
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent as ReactKeyboardEvent, type PointerEvent as ReactPointerEvent } from "react"
import { Activity, Brain, Folder, LayoutGrid, X, type LucideIcon } from "lucide-react"

import { Button } from "@/components/ui/button"
import { keyboardAwaited } from "@/components/ui/confirm-host"
import { useSessionSafe } from "@/hooks/use-auth"
import { useUserPreference } from "@/hooks/use-user-preference"
import { cn } from "@/lib/utils"

import { snapshotScroll } from "./focus"
import { v5PanelAvailable } from "./restricted"
import { panelKeysBelongElsewhere, shortcutBelongsElsewhere, shortcutLabel, v5PanelShortcut, V5_PANEL_SHORTCUTS } from "./shortcuts"
import { V5ArtifactsTab } from "./tabs/artifacts-tab"
import { V5FilesTab } from "./tabs/files-tab"
import { V5MemoryTab } from "./tabs/memory-tab"
import { V5WorkTab } from "./tabs/work-tab"
import { V5_PANEL_TABS, V5_PANEL_TAB_LABELS, type V5PanelDocument, type V5PanelFile, type V5PanelTab, type V5RightPanelProps } from "./types"
import { useV5PanelLayout, type V5PanelLayout } from "./use-panel-layout"
import { clampV5PanelWidth, nextV5Preset, v5PanelMax, v5PanelWidthKey, V5_PANEL_CLOSE_BELOW, V5_PANEL_DEFAULT, V5_PANEL_MIN, V5_PANEL_STEP } from "./width"

const WorkbookOpener = dynamic(() => import("@/components/features/crew-files/open-in-craft").then(module => module.WorkbookOpener))
const ChatDocumentOpener = dynamic(() => import("@/components/features/crew-files/open-in-craft").then(module => module.ChatDocumentOpener))
const ICONS: Record<V5PanelTab, LucideIcon> = { artifacts: LayoutGrid, work: Activity, memory: Brain, files: Folder }
export const V5_PANEL_ID = "v5-right-panel"
/** Tabs that show an open document instead of their list (as in the prototype: Work and Memory never cover it). */
const DOCUMENT_TABS: readonly V5PanelTab[] = ["artifacts", "files"]

/**
 * Chat v5 right panel, variant C: a 48 px icon rail on the right, one panel for the tabs and the opened document,
 * one resize handle. On a tablet the panel lies over the thread with a scrim, beside the rail; on a phone it is a
 * bottom sheet with the tabs as chips and no rail. Only trusted chats have it (P13).
 */
export function V5RightPanel(props: V5RightPanelProps) {
  if (!v5PanelAvailable(props.executionProfile)) return null
  const scope = JSON.stringify([props.workspaceId, props.viewerId, props.agentId, props.sessionId])
  return <V5RightPanelBody key={scope} {...props} />
}

/** The width preference of the signed-in person (P4), through the same mechanism as the old drawer's width. */
function useV5PanelWidth(): [number, (width: number) => void] {
  const { data } = useSessionSafe()
  const userId = data?.user?.id ?? "anonymous"
  const [saved, save] = useUserPreference<number>(v5PanelWidthKey(userId), V5_PANEL_DEFAULT)
  return [Number.isFinite(saved) ? saved : V5_PANEL_DEFAULT, save]
}

function V5RightPanelBody({ sessionId, agentId, agentName, crewName, open, onOpenChange, activeTab, onTabChange, openDocument, onCloseDocument, onAddFileToMessage, onOpenAttachment, runActive,
  workspaceId, viewerId, workHeader, workTakeover, artifactDrafts, artifactAudienceConfirmed }: V5RightPanelProps) {
  const layout = useV5PanelLayout()
  const sheetPanel = useSheetPanel()
  const [savedWidth, saveWidth] = useV5PanelWidth()
  const asideRef = useRef<HTMLElement>(null)
  const closeRef = useRef<HTMLButtonElement>(null)
  const railRefs = useRef<Partial<Record<V5PanelTab, HTMLButtonElement | null>>>({})
  const [drag, setDrag] = useState<{ pointerId: number; width: number } | null>(null)

  const [filePreview, setFilePreview] = useState<{ file: V5PanelFile; opener: HTMLButtonElement } | null>(null)
  const file = filePreview?.file
  const documentVisible = Boolean(openDocument && openDocument.visible !== false)
  const showsFile = !!file && !!workspaceId && activeTab === "files" && !documentVisible
  const [fileDirty, setFileDirty] = useState(false)
  const closeFile = () => { setFileDirty(false); setFilePreview(null) }
  // The opened file's unsaved text goes with it: ask before another one takes its place.
  const leaveFile = (go: () => void) => leaveFileEdits(fileDirty, () => { setFileDirty(false); go() })
  // How many live editors each host holds. Only they have to stay drawn; a preview, a picture or a text is hidden.
  const [editors, setEditors] = useState({ document: 0, file: 0 })
  const keepDrawn = useMemo(() => {
    const keeper = (slot: "document" | "file") => () => {
      setEditors(now => ({ ...now, [slot]: now[slot] + 1 }))
      return () => setEditors(now => ({ ...now, [slot]: now[slot] - 1 }))
    }
    return { document: keeper("document"), file: keeper("file") }
  }, [])
  // The previewed file keeps its own host, so another tab or a document over it only hides it.
  const fileDoc: V5PanelDocument | null = file && workspaceId ? {
    id: JSON.stringify(["file", file.crewId, file.path]),
    title: file.name,
    opener: filePreview?.opener,
    content: <FileWorkspace file={{ path: file.path, name: file.name, scope: { kind: "crew", crewId: file.crewId } }}
      agentId={agentId} workspaceId={workspaceId} readOnly={!file.canEdit} canEdit={file.canEdit} subtitle={file.where} onClose={closeFile} onDirtyChange={setFileDirty}
      viewer={isWorkbookName(file.name) ? (download, preview) => <WorkbookOpener key={download} workspaceId={workspaceId} chatId={sheetPanel?.chatId ?? undefined}
        download={download} name={file.name} onOpen={sheetPanel ? pageId => { closeFile(); sheetPanel.open(pageId) } : undefined} fallback={preview} />
        : opensAsChatDocument(file.name) && onOpenAttachment ? (download, preview) => <ChatDocumentOpener key={download} workspaceId={workspaceId} agentId={agentId} chatId={sessionId ?? undefined}
          download={download} name={file.name} fallback={preview} onAttached={att => { onOpenAttachment(att, filePreview.opener); closeFile() }} />
        : undefined} />,
  } : null
  // The document of the panel now: the one the keyboard, the title and Escape are about.
  const doc: V5PanelDocument | null = showsFile ? fileDoc : openDocument ?? null
  const docShown = Boolean(doc && doc.visible !== false && DOCUMENT_TABS.includes(activeTab))
  const docOnScreen = open && docShown
  // On a phone Expand makes the sheet as tall as the screen; on a tablet and a desktop the panel covers the whole row.
  const maximized = Boolean(doc?.maximized) && docOnScreen
  const rowWidth = () => asideRef.current?.parentElement?.getBoundingClientRect().width ?? 0
  const width = drag ? Math.max(V5_PANEL_CLOSE_BELOW, drag.width) : clampV5PanelWidth(savedWidth, rowWidth())
  const title = V5_PANEL_TAB_LABELS[activeTab]

  // A maximised document that is no longer on screen gives the thread its room back.
  const unmaximize = doc?.onMaximizedChange
  useEffect(() => {
    if (doc?.maximized && !docOnScreen) unmaximize?.(false)
  }, [doc?.maximized, docOnScreen, unmaximize])

  // Maximised, the panel lies over the whole row: what is under it is out of reach for the keyboard too.
  useEffect(() => {
    const row = asideRef.current?.parentElement
    if (!maximized || !row) return
    const covered = [...row.children].filter((child): child is HTMLElement => child instanceof HTMLElement && !child.hasAttribute("data-v5-panel-part") && !child.inert)
    covered.forEach(child => { child.inert = true })
    return () => covered.forEach(child => { child.inert = false })
  }, [maximized])

  const selectTab = useCallback((tab: V5PanelTab) => {
    if (open && tab === activeTab) { onOpenChange(false); return }
    if (tab !== activeTab) onTabChange(tab)
    if (!open) onOpenChange(true)
  }, [open, activeTab, onOpenChange, onTabChange])

  // ⌥1–⌥4 and ⌥0, by physical key, and never while the person is typing.
  const shortcutRef = useRef({ selectTab, open, onOpenChange })
  shortcutRef.current = { selectTab, open, onOpenChange }
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      const action = v5PanelShortcut(event)
      if (!action || panelKeysBelongElsewhere(event.target)) return
      event.preventDefault()
      const current = shortcutRef.current
      if (action.kind === "toggle") current.onOpenChange(!current.open)
      else current.selectTab(action.tab)
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [])

  // Over the thread (tablet, phone), Escape anywhere closes it, and opening it takes the keyboard.
  const overlay = layout !== "desktop"
  // P1: the rail stays on screen with the panel closed, on a desktop and on a tablet (where the panel lies over the
  // thread beside it). A phone has no rail: the thread header's panel button opens the bottom sheet.
  const railShown = layout !== "phone" && !maximized
  useEffect(() => {
    if (!overlay || !open) return
    const onKey = (event: KeyboardEvent) => { if (event.key === "Escape" && !event.defaultPrevented && !shortcutBelongsElsewhere(event.target)) onOpenChange(false) }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [overlay, open, onOpenChange])
  // A panel that was open already and only comes to lie over the thread (the window got narrower, a tablet was turned)
  // leaves the keyboard in the document the person is typing in.
  const wasOpen = useRef(false)
  useEffect(() => {
    const opened = open && !wasOpen.current
    wasOpen.current = open
    if (overlay && open && (opened || !asideRef.current?.contains(document.activeElement))) closeRef.current?.focus({ preventScroll: true })
  }, [overlay, open])

  // The Files button is hidden while its preview is open. Move the keyboard
  // into the reader so Escape and the download link are reachable immediately.
  useLayoutEffect(() => {
    if (!showsFile || !open) return
    asideRef.current?.querySelector<HTMLButtonElement>('[data-v5-file-host] button[aria-label="Back to chat"]')?.focus({ preventScroll: true })
  }, [showsFile, open, file])

  // P15: when the document goes, the keyboard goes back to the thread card that opened it, and the thread stays put.
  const previousDoc = useRef<{ id: string; opener: Element | null | undefined } | null>(null)
  useLayoutEffect(() => {
    const previous = previousDoc.current
    previousDoc.current = doc ? { id: doc.id, opener: doc.opener } : null
    if (!previous || previous.id === doc?.id || !previous.opener) return
    const opener = previous.opener
    const restore = snapshotScroll(opener)
    const panel = asideRef.current
    let second = 0
    const first = requestAnimationFrame(() => {
      second = requestAnimationFrame(() => {
        const active = document.activeElement
        // A document under it, or the one that took its place, may be about to take the keyboard itself.
        if (!keyboardAwaited() && opener instanceof HTMLElement && opener.isConnected && (!active || active === document.body || panel?.contains(active))) opener.focus({ preventScroll: true })
        restore()
      })
    })
    return () => { cancelAnimationFrame(first); cancelAnimationFrame(second) }
  }, [doc?.id]) // eslint-disable-line react-hooks/exhaustive-deps -- only a change of document matters

  const closePanel = () => {
    onOpenChange(false)
    if (railShown) requestAnimationFrame(() => railRefs.current[activeTab]?.focus({ preventScroll: true }))
  }

  const onPanelKeyDown = (event: ReactKeyboardEvent) => {
    if (event.key !== "Escape" || event.defaultPrevented) return
    event.preventDefault()
    if (docOnScreen) {
      if (showsFile) closeFile()
      else onCloseDocument()
    }
    else closePanel()
  }

  // One handle: pointer, keyboard (←/→, Home/End), double-click for preset widths, below 260 px closes.
  const commit = (next: number) => saveWidth(clampV5PanelWidth(next, rowWidth()))
  const onHandleKey = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    const next = event.key === "ArrowLeft" ? width + V5_PANEL_STEP : event.key === "ArrowRight" ? width - V5_PANEL_STEP
      : event.key === "Home" ? V5_PANEL_MIN : event.key === "End" ? v5PanelMax(rowWidth()) : null
    if (next === null) return
    event.preventDefault()
    commit(next)
  }
  const fromPointer = (clientX: number) => {
    const row = asideRef.current?.parentElement?.getBoundingClientRect()
    const rail = layout === "desktop" ? 48 : 0
    return row && row.width > 0 ? row.right - rail - clientX : width
  }
  const onHandleDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (event.button !== 0) return
    event.preventDefault()
    event.currentTarget.setPointerCapture?.(event.pointerId)
    setDrag({ pointerId: event.pointerId, width })
  }
  const onHandleMove = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (drag?.pointerId !== event.pointerId) return
    setDrag({ pointerId: event.pointerId, width: fromPointer(event.clientX) })
  }
  const onHandleUp = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (drag?.pointerId !== event.pointerId) return
    event.currentTarget.releasePointerCapture?.(event.pointerId)
    const final = fromPointer(event.clientX)
    setDrag(null)
    if (final < V5_PANEL_CLOSE_BELOW) onOpenChange(false)
    else commit(final)
  }

  // A document's editor works only while the browser draws it: with the panel closed it still has to save what was
  // typed. So a panel with an editor then stays in place unseen, out of the layout and out of reach, instead of being
  // taken away. Without one it is hidden like anything else.
  const unseen = !open && (Boolean(openDocument) && editors.document > 0 || Boolean(fileDoc) && editors.file > 0)
  const asideStyle: CSSProperties | undefined = unseen ? { ...(layout === "desktop" ? { width } : {}), opacity: UNSEEN_OPACITY } : layout === "desktop" && !maximized ? { width } : undefined
  const closing = Boolean(drag && drag.width < V5_PANEL_CLOSE_BELOW)

  return <>
    {overlay && open && <div data-v5-panel-part="" data-testid="v5-panel-scrim" aria-hidden onClick={() => onOpenChange(false)}
      className={cn("z-40 bg-background/40 backdrop-blur-[2px] motion-safe:animate-in motion-safe:fade-in", layout === "phone" ? "fixed inset-0" : "absolute inset-y-0 left-0 right-12")} />}
    <div data-v5-panel-part="" role="separator" aria-orientation="vertical" aria-label="Resize side panel" aria-controls={V5_PANEL_ID}
      aria-valuemin={V5_PANEL_MIN} aria-valuemax={v5PanelMax(rowWidth())} aria-valuenow={Math.round(width)} aria-valuetext={`Side panel ${Math.round(width)} pixels wide`}
      tabIndex={0} title="Drag to resize · double-click for preset widths" hidden={layout !== "desktop" || !open || maximized}
      data-closing={closing || undefined}
      onKeyDown={onHandleKey} onDoubleClick={() => commit(nextV5Preset(width, rowWidth()))}
      onPointerDown={onHandleDown} onPointerMove={onHandleMove} onPointerUp={onHandleUp} onPointerCancel={() => setDrag(null)}
      className="group relative z-10 -mx-1 flex w-2 shrink-0 cursor-col-resize touch-none select-none items-center justify-center rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-ring">
      <span aria-hidden className="h-full w-px bg-border transition-colors group-hover:bg-primary group-focus-visible:bg-primary group-data-[closing]:bg-destructive" />
      <span aria-hidden className="absolute h-9 w-1 rounded-full bg-primary opacity-0 transition-opacity coarse:opacity-100 group-hover:opacity-100 group-focus-visible:opacity-100" />
    </div>
    <aside ref={asideRef} id={V5_PANEL_ID} data-v5-panel-part="" data-testid="v5-right-panel" data-layout={layout} data-maximized={maximized || undefined}
      aria-label={docOnScreen && doc ? doc.title : `${title} panel`} hidden={!open && !unseen} inert={unseen} aria-hidden={unseen || undefined} data-unseen={unseen || undefined} style={asideStyle} onKeyDown={onPanelKeyDown}
      className={cn("flex min-h-0 flex-col bg-sidebar text-foreground", unseen ? unseenPlacement(layout) : panelPlacement(layout, maximized, docShown), closing && "opacity-60")}>
      <PanelHeader layout={layout} title={title} activeTab={activeTab} runActive={runActive} onSelect={tab => { if (tab !== activeTab) onTabChange(tab) }} onClose={closePanel} closeRef={closeRef} />
      <div className="relative flex min-h-0 flex-1 flex-col">
        {(!docShown || showsFile) && <div hidden={showsFile} className="min-h-0 flex-1 overflow-y-auto" data-testid={`v5-tab-${activeTab}`}>
          {activeTab === "artifacts" ? <V5ArtifactsTab agentId={agentId} agentName={agentName} crewName={crewName} workspaceId={workspaceId ?? null} chatId={sessionId ?? null} viewerId={viewerId ?? null} runActive={runActive} drafts={artifactDrafts} audienceConfirmed={artifactAudienceConfirmed} />
            : activeTab === "work" ? <V5WorkTab agentId={agentId} workspaceId={workspaceId ?? null} header={workHeader} takeover={workTakeover} />
            : activeTab === "memory" ? <V5MemoryTab agentId={agentId} workspaceId={workspaceId ?? null} />
            : <V5FilesTab agentId={agentId} workspaceId={workspaceId ?? null} chatId={sessionId ?? null} onAddFileToMessage={onAddFileToMessage}
              onPreviewFile={(selected, opener) => leaveFile(() => setFilePreview({ file: selected, opener }))}
              onPreviewAttachment={(att, _crewId, opener) => leaveFile(() => { setFilePreview(null); onOpenAttachment?.(att, opener) })} />}
        </div>}
        {/* A hidden file is no document of the panel: it holds nothing back and closes only by its own button. */}
        {([{ slot: "document", shown: openDocument, current: !showsFile }, { slot: "file", shown: fileDoc, current: showsFile }] as const).map(({ slot, shown, current }) => {
          if (!shown) return null
          const away = !current || !docShown, drawn = away && editors[slot] > 0
          return <section key={slot} data-v5-document-host={slot === "document" || current ? "" : undefined} data-v5-file-host={slot === "file" ? "" : undefined} data-testid={current ? "v5-document-host" : `v5-kept-${slot}`}
            aria-label={shown.title} hidden={away && !drawn} inert={drawn} aria-hidden={drawn || undefined} data-unseen={drawn || undefined} style={drawn && !unseen ? { opacity: UNSEEN_OPACITY } : undefined}
            // Under another tab or a file an editor stays drawn for the same reason, unseen and out of reach.
            // In a closed panel the panel itself is see-through; twice would come close to nothing again.
            className={cn(drawn ? "pointer-events-none absolute inset-0" : "flex-1", "flex min-h-0 flex-col [&_[data-testid=sheet-side-panel]]:border-l-0 [&>*]:min-h-0 [&>*]:flex-1")}>
            <KeepDrawn.Provider value={keepDrawn[slot]}><DocumentOnScreen.Provider value={current && docOnScreen}>{shown.content}</DocumentOnScreen.Provider></KeepDrawn.Provider>
          </section>
        })}
      </div>
    </aside>
    <nav data-v5-panel-part="" data-testid="v5-rail" aria-label="Side panel" hidden={!railShown}
      className="flex w-12 shrink-0 flex-col items-center gap-1 border-l bg-sidebar py-2">
      {V5_PANEL_TABS.map(tab => {
        const Icon = ICONS[tab]
        const current = open && activeTab === tab
        const label = V5_PANEL_TAB_LABELS[tab]
        return <button key={tab} ref={element => { railRefs.current[tab] = element }} type="button" data-testid={`v5-rail-${tab}`}
          aria-label={tab === "work" && runActive ? `${label}, a task is running` : label} aria-current={current ? "page" : undefined}
          aria-controls={V5_PANEL_ID} aria-keyshortcuts={V5_PANEL_SHORTCUTS.tabs[tab]} onClick={() => selectTab(tab)}
          className={cn("group relative flex size-9 items-center justify-center rounded-lg text-muted-foreground outline-none transition-colors hover:bg-accent hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring",
            current && "bg-accent text-foreground shadow-[inset_0_0_0_1px_var(--border)]")}>
          <Icon className="size-[17px]" aria-hidden />
          {tab === "work" && runActive && <span data-testid="v5-work-dot" aria-hidden className="absolute right-1.5 top-1.5 size-[7px] rounded-full bg-primary motion-safe:animate-pulse" />}
          <span aria-hidden className="pointer-events-none absolute right-[calc(100%+8px)] top-1/2 z-50 hidden -translate-y-1/2 items-center gap-2 whitespace-nowrap rounded-lg bg-foreground px-2.5 py-1 text-xs font-medium text-background shadow-md group-hover:inline-flex group-focus-visible:inline-flex">
            {label}<kbd className="font-sans text-micro opacity-65">{shortcutLabel(tab)}</kbd>
          </span>
        </button>
      })}
      {/* Browser and Side chat go below a separator once decided (P1); until then nothing is drawn. */}
    </nav>
  </>
}

/** The same size as when it is open, so nothing in the document moves; never outside the window or behind the page, where it is not drawn. */
function unseenPlacement(layout: V5PanelLayout): string {
  return cn("pointer-events-none z-10", layout === "phone" ? "fixed inset-x-0 bottom-0 h-[min(85dvh,calc(100dvh-3rem))]" : "absolute inset-y-0 right-12",
    layout === "tablet" && "w-[min(640px,92%)]", layout === "desktop" && "max-w-[calc(100%-3rem)]")
}

function panelPlacement(layout: V5PanelLayout, maximized: boolean, docShown: boolean): string {
  // On a phone the sheet stands on the on-screen keyboard, not behind it (--keyboard-inset, layout/phone-keyboard).
  if (layout === "phone") return cn("fixed inset-x-0 bottom-[var(--keyboard-inset,0px)] z-50 border-t shadow-xl motion-safe:animate-in motion-safe:slide-in-from-bottom-4",
    maximized ? "h-[calc(100dvh-var(--keyboard-inset,0px))] pt-[env(safe-area-inset-top)]" : "h-[min(85dvh,calc(100dvh-3rem-var(--keyboard-inset,0px)))] rounded-t-xl")
  if (layout === "tablet" && maximized) return "absolute inset-0 z-50 w-auto"
  if (layout === "tablet") return cn("absolute inset-y-0 right-12 z-50 border-l shadow-xl motion-safe:animate-in motion-safe:slide-in-from-right-4", docShown ? "w-[min(640px,92%)]" : "w-[min(440px,88%)]")
  if (maximized) return "absolute inset-0 z-30 w-auto border-l"
  return "relative shrink-0 border-l min-w-[300px] max-w-[calc(100%-380px)]"
}

function PanelHeader({ layout, title, activeTab, runActive, onSelect, onClose, closeRef }: {
  layout: V5PanelLayout; title: string; activeTab: V5PanelTab; runActive: boolean
  onSelect: (tab: V5PanelTab) => void; onClose: () => void; closeRef: React.RefObject<HTMLButtonElement | null>
}) {
  const close = <Button ref={closeRef} type="button" variant="ghost" size="icon" aria-label="Close side panel" onClick={onClose}
    className={cn("size-8 shrink-0", layout !== "desktop" && "size-[44px]")}><X className="size-4" aria-hidden /></Button>
  // Desktop and tablet: the rail names the tabs, the header only says which one is open (P3).
  if (layout !== "phone") return <header className="flex h-11 shrink-0 items-center gap-2 border-b pl-3.5 pr-2">
    <h2 className="min-w-0 flex-1 truncate text-sm font-semibold">{title}</h2>{close}
  </header>
  // A phone has no rail: the tabs are chips (variant E). The phone sheet has a fixed height; the grab handle only marks it.
  return <header className="shrink-0 border-b">
    {layout === "phone" && <div aria-hidden data-testid="v5-panel-grab" className="flex justify-center pt-1.5"><i className="block h-1 w-9 rounded-full bg-border" /></div>}
    <div className="flex items-center gap-1 px-2 py-1.5">
      <div role="tablist" aria-label="Side panel" className="flex min-w-0 flex-1 gap-1 overflow-x-auto [scrollbar-width:none]">
        {V5_PANEL_TABS.map(tab => {
          const Icon = ICONS[tab]
          const selected = tab === activeTab
          return <button key={tab} type="button" role="tab" aria-selected={selected} aria-controls={V5_PANEL_ID} data-testid={`v5-chip-${tab}`} onClick={() => onSelect(tab)}
            className={cn("relative inline-flex min-h-9 coarse:min-h-[44px] shrink-0 items-center gap-1.5 rounded-full border px-3 text-sm outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring",
              selected ? "border-primary/40 bg-primary/10 font-medium text-foreground" : "border-transparent text-muted-foreground hover:bg-accent hover:text-foreground")}>
            <Icon className="size-3.5" aria-hidden /><span>{V5_PANEL_TAB_LABELS[tab]}</span>
            {tab === "work" && runActive && <span aria-hidden className="size-1.5 rounded-full bg-primary" />}
          </button>
        })}
      </div>
      {close}
    </div>
    <h2 className="sr-only">{title}</h2>
  </header>
}
