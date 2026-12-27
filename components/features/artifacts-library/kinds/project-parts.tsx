"use client"

import * as React from "react"
import { ChevronDown, FileCode2, History, Maximize2, MessageSquarePlus, MousePointerClick } from "lucide-react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import type { ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import { ArtifactAgentMode, ArtifactDrawerSection, ArtifactHeader, ArtifactTool, useArtifactFrame, useFrameMenu, type FrameAction, type FrameStatus } from "../frame"
import type { ShareVersionState } from "../sharing/share-version"
import { sharedName } from "../sharing/shared-label"

/** What a kind body tells the detail about the open artifact: its chip and whether this person may change it. */
export interface KindReport {
  status: FrameStatus | null
  canEdit: boolean
  /** The server lets this person write the project, so its source editor is offered. */
  canWrite?: boolean
  /** An App made of blocks: the kind clients can open with a link. */
  blocks?: boolean
  /** The version on screen. */
  version?: number
  /** The versions of this project, for the one Share; only for a person who may choose what readers see. */
  share?: ShareVersionState
}

/** The versions Share offers, or nothing when the server does not let this person share. */
export const shareState = ({ canWrite, data, version }: ArtifactViewerParts): ShareVersionState | undefined =>
  canWrite && data.can_share === true ? { latest: version.latest, shared: version.shared, isPrivate: data.private_audience, shown: version.kept ?? version.shown, waiting: version.kept !== null } : undefined

/** Reports to the detail while mounted and clears the report when the body leaves. */
export function useKindReport(onReport: ((report: KindReport | null) => void) | undefined, report: KindReport) {
  const key = JSON.stringify(report)
  React.useEffect(() => { onReport?.(JSON.parse(key) as KindReport) }, [onReport, key])
  React.useEffect(() => () => onReport?.(null), [onReport])
}

/** A reader: the server names the shared version as their latest, so a newer one stays unknown to them. An administrator who only reads still sees every version. */
const onlyShared = ({ canWrite, version }: ArtifactViewerParts) => !canWrite && !version.viewingOld && version.latest === version.shared && !version.wasShared
const versionName = (parts: ArtifactViewerParts) => onlyShared(parts) ? "Shared version" : !parts.version.viewingOld ? "Latest" : parts.version.shown === parts.version.shared ? sharedName(parts.version.wasShared) : "Older"

/** The version in the header: Latest and Shared, the shown older one, and the full history in the drawer. */
export function VersionMenu({ parts }: { parts: ArtifactViewerParts }) {
  const frame = useArtifactFrame()
  const { latest, shared, shown, viewingOld } = parts.version
  const reader = onlyShared(parts)
  const name = versionName(parts)
  return <DropdownMenu>
    <DropdownMenuTrigger asChild>
      <ArtifactTool icon={History} label={`Version: v${shown} · ${name}`} className="[&>svg]:hidden" text={<span className="inline-flex items-center gap-1 text-xs"><span className="font-mono">v{shown}</span><span className={viewingOld ? undefined : "hidden @4xl/bar:inline"}>{name}</span><ChevronDown aria-hidden className="size-3" /></span>} />
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" className="w-60">
      <DropdownMenuLabel className="text-xs text-muted-foreground">Versions</DropdownMenuLabel>
      {reader ? <DropdownMenuItem disabled>Shared version · v{shown}</DropdownMenuItem> : <>
        <DropdownMenuItem onSelect={() => parts.version.pick("latest")} data-on={!viewingOld}>Latest · v{latest}</DropdownMenuItem>
        {shared > 0 && shared !== latest && <DropdownMenuItem onSelect={() => parts.version.pick("shared")} data-on={shown === shared}>{sharedName(parts.version.wasShared)} · v{shared}<small className="ml-auto text-xs text-muted-foreground">{parts.version.wasShared ? "Private now" : "What readers see"}</small></DropdownMenuItem>}
        {shared === 0 && <DropdownMenuItem disabled>No version is shared yet</DropdownMenuItem>}
        {viewingOld && shown !== shared && <DropdownMenuItem data-on>v{shown}</DropdownMenuItem>}
      </>}
      {parts.history && <>
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => frame?.openDrawer("history")}><History aria-hidden />Version history</DropdownMenuItem>
      </>}
    </DropdownMenuContent>
  </DropdownMenu>
}

/** Opens `target` in full screen; null where the browser has none. `target` holds the page alone: nothing of the frame comes along. */
export function useFullScreen(target: React.RefObject<HTMLElement | null>): (() => void) | null {
  const [supported, setSupported] = React.useState(false)
  React.useEffect(() => { setSupported(typeof document !== "undefined" && document.fullscreenEnabled === true) }, [])
  return supported ? () => { void target.current?.requestFullscreen?.().catch(() => {}) } : null
}

/**
 * The header of a project's page (an App): its version, Comment and
 * full screen in the row, and the rest (its pages, `actions`) in the frame's
 * menu. Nothing of this is drawn over the page. What a narrow row has no room for is in the menu; on a phone that is all of it.
 */
export function ProjectHeader({ parts, page, actions = [] }: { parts: ArtifactViewerParts; page: React.RefObject<HTMLElement | null>; actions?: FrameAction[] }) {
  const frame = useArtifactFrame()
  const room = frame?.headerRoom ?? "full"
  const short = room !== "full"
  const least = room === "least"
  const fullScreen = useFullScreen(page)
  const { select, screens, screen, version } = parts
  const commentLabel = select.on ? "Stop selecting" : "Add a comment"
  const comment = () => {
    if (frame?.layout === "desktop") frame.openDrawer(select.on ? null : "comments")
    select.toggle()
  }
  useFrameMenu("project", [
    ...(short && select.available ? [{ id: "comment", label: commentLabel, icon: MessageSquarePlus, onSelect: comment }] : []),
    ...(short && fullScreen ? [{ id: "full-screen", label: "Open full screen", icon: Maximize2, onSelect: fullScreen }] : []),
    ...(least ? [{ id: "version", label: `Version: v${version.shown} · ${versionName(parts)}`, icon: History, items: !onlyShared(parts) ? [
      { id: "latest", label: `Latest · v${version.latest}`, checked: !version.viewingOld, onSelect: () => version.pick("latest") },
      ...(version.shared > 0 && version.shared !== version.latest ? [{ id: "shared", label: `${sharedName(parts.version.wasShared)} · v${version.shared}`, checked: version.shown === version.shared, onSelect: () => version.pick("shared") }] : []),
    ] : [{ id: "shared", label: `Shared version · v${version.shown}`, checked: true }] }] : []),
    ...(screens.length > 1 ? [{ id: "pages", label: `Page: ${parts.labelOf(screen)}`, icon: FileCode2,
      items: screens.map(path => ({ id: path, label: parts.labelOf(path), checked: path === screen, onSelect: () => parts.setScreen(path) })) }] : []),
    ...actions,
  ], { history: Boolean(parts.history) && !least, comments: select.available })
  return <>
    <ArtifactHeader place="version"><VersionMenu parts={parts} /></ArtifactHeader>
    <ArtifactHeader place="tools">
      {!short && select.available && <ArtifactTool icon={MessageSquarePlus} label={commentLabel} on={select.on} onClick={comment} />}
      {!short && fullScreen && <ArtifactTool icon={Maximize2} label="Open full screen" onClick={fullScreen} />}
    </ArtifactHeader>
  </>
}

const NOTICE_MS = 6_000

/**
 * The page itself, from the header down to the last pixel. Only a banner that
 * needs an answer takes room above it; a hint and a short confirmation float
 * over its lower edge, take no clicks and never move the page.
 */
export function PageStage({ parts, page, note, frameStyle, frameClass, children, ...attributes }: {
  parts: ArtifactViewerParts; page: React.RefObject<HTMLDivElement | null>; /** Said above the page, outside full screen. */ note?: React.ReactNode; frameStyle?: React.CSSProperties; frameClass?: string; children: React.ReactNode
} & Omit<React.HTMLAttributes<HTMLDivElement>, "children">) {
  const [quiet, setQuiet] = React.useState("")
  const { notice } = parts
  React.useEffect(() => {
    if (!notice) { setQuiet(""); return }
    const timer = window.setTimeout(() => setQuiet(notice), NOTICE_MS)
    return () => window.clearTimeout(timer)
  }, [notice])
  const float = "max-w-full rounded-full border bg-card/95 px-3 py-1.5 text-xs shadow-md empty:hidden"
  return <div {...attributes} className="@container flex min-h-0 flex-1 flex-col bg-background">
    <div className="grid w-full shrink-0 gap-2 p-2 empty:hidden">{note}{parts.banners}</div>
    <div className="relative flex min-h-0 flex-1 justify-center">
      <div ref={page} data-app-frame style={frameStyle} className={cn("relative flex min-h-0 w-full min-w-0 flex-col overflow-hidden", frameClass)}>
        {children}
        {/* The composer floats over the preview on a wide stage and follows it on a narrow one. */}
        {parts.pinCard}
      </div>
      <div className="pointer-events-none absolute inset-x-3 bottom-3 z-[1] grid justify-items-center gap-1.5">
        {parts.select.hint && <div className={float}>{parts.select.hint}</div>}
        <p role="status" aria-live="polite" className={cn(float, notice === quiet && "sr-only")}>{notice}</p>
      </div>
    </div>
  </div>
}

/**
 * The drawer side of a project: the comment queue under Comments, the
 * version list under History, and Propose in the Agent tab when the server
 * lets this person send comments to the source agent (send_to_agent and
 * the chat dispatcher, the same path the viewer always used).
 */
export function ProjectDrawer({ parts }: { parts: ArtifactViewerParts }) {
  const frame = useArtifactFrame()
  const startSelecting = () => {
    if (!parts.select.on) parts.select.toggle()
    if (frame && frame.layout !== "desktop") frame.openDrawer(null)
  }
  return <>
    <ArtifactDrawerSection tab="comments" label="Comments">
      <div className="grid content-start">
        <p className="flex items-center gap-2 border-b px-3.5 py-2 text-xs text-muted-foreground">
          {parts.data.comments.length} {parts.data.comments.length === 1 ? "comment" : "comments"}{parts.waiting > 0 ? ` · ${parts.waiting} waiting` : ""}
        </p>
        {parts.queue}
        {parts.sendBar}
        {parts.select.available && <p className="px-3.5 py-2.5 text-xs text-muted-foreground">Pin a comment on the preview with Comment.</p>}
      </div>
    </ArtifactDrawerSection>
    {parts.history && <ArtifactDrawerSection tab="history" label="History" icon={History}><div className="p-3">{parts.history}</div></ArtifactDrawerSection>}
    {parts.sendBar && <ArtifactAgentMode mode="propose">
      <div className="grid gap-2.5 text-sm">
        <p className="text-muted-foreground">Select a part of the preview and say what should change. The comment waits in the queue; the agent starts only when you send it, and each change becomes a new version.</p>
        {parts.select.available && <Button type="button" size="sm" variant="secondary" className="justify-self-start coarse:min-h-[44px]" onClick={startSelecting}>
          <MousePointerClick aria-hidden />Select a part
        </Button>}
        <div className="rounded-card border">{parts.sendBar}</div>
      </div>
    </ArtifactAgentMode>}
  </>
}
