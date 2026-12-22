"use client"

import * as React from "react"
import { useRouter } from "next/navigation"
import { Code2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { useArtifactViewer, type ArtifactViewerTarget } from "@/components/features/chat/artifact-context/projects/artifact-viewer-context"
import { ArtifactViewerPanel, type ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import { parseDashboardManifest } from "@/lib/pages/artifact-dashboard"
import { usePage } from "@/hooks/use-pages"
import { ArtifactFrame, useArtifactFrame, type FrameCapabilities } from "../frame"
import { KINDS, kindOf } from "../kinds"
import { artifactsProjectHref, libraryItems } from "../library-items"
import { ShareDialog } from "../sharing/share-dialog"
import type { ShareVersionState } from "../sharing/share-version"
import { AppProjectView } from "./app/app-view"
import { DashboardProjectView } from "./dashboard/dashboard-view"
import { shareState, type KindReport } from "./project-parts"

type Section = "history" | "comments" | null
type Drawer = (section: Section) => void

/**
 * The App or Dashboard a chat opened, in the same ArtifactFrame and kind view
 * as in Artifacts, laid out for the panel's width. The viewer keeps every rule
 * and the chat keeps its own path to the agent (`sendToAgent`), so a comment is
 * sent from its card and there is no Agent tab. Slides, a design system and an
 * unsupported format keep the viewer's own layout.
 */
export function ChatArtifactPanel({ covers }: { /** The panel covers the chat (a phone). */ covers: boolean }) {
  const viewer = useArtifactViewer()
  const drawer = React.useRef<Drawer | null>(null)
  const onSection = React.useCallback((section: Section) => { drawer.current?.(section); return drawer.current !== null }, [])
  if (!viewer?.target) return null
  const { workspaceId, target, close } = viewer
  return <ArtifactViewerPanel variant={covers ? "fullscreen" : "pane"} onSection={onSection} render={parts =>
    parts.previewKind === "slides" || parts.previewKind === "design-system" || parts.previewKind === "unsupported" ? undefined
      : <ChatFrame workspaceId={workspaceId} target={target} parts={parts} covers={covers} onClose={close} drawer={drawer} />} />
}

function ChatFrame({ workspaceId, target, parts, covers, onClose, drawer }: {
  workspaceId: string; target: ArtifactViewerTarget; parts: ArtifactViewerParts; covers: boolean; onClose: () => void; drawer: React.RefObject<Drawer | null>
}) {
  const { data, version } = parts
  const [report, setReport] = React.useState<KindReport | null>(null)
  const [sharing, setSharing] = React.useState(false)
  const router = useRouter()
  const versions = shareState(parts)
  const files = data.manifest.files
  // As in the library: an interactive project is an App whatever data it declares.
  const interactive = files.some(file => file.path === "interactive.json")
  const kind = kindOf({ kind: parseDashboardManifest(files) ? "dashboard" : "project", interactive })
  const name = data.name ?? data.slug ?? target.slug
  const caps: FrameCapabilities = { access: "ok", canEdit: report?.canEdit === true, status: report?.status ?? null, agent: null,
    actions: parts.editSourceHref ? [{ id: "edit-source", label: "Edit source", icon: Code2, onSelect: () => router.push(parts.editSourceHref!) }] : [] }
  return <ArtifactFrame name={name} kind={kind} caps={caps} onHome={onClose}
    href={`/artifacts/${encodeURIComponent(data.page_id)}`} onShare={versions ? () => setSharing(true) : undefined}
    statusFoot={`${KINDS[kind.kind].label}${version.shared ? ` · shared v${version.shared}` : " · not shared yet"}`}
    panel={{ onClose, covers, openHref: artifactsProjectHref(data.page_id, workspaceId) }}>
    <DrawerControl target={target} drawer={drawer} />
    {kind.kind === "dashboard"
      ? <DashboardProjectView workspaceId={workspaceId} parts={parts} onReport={setReport} />
      : <AppProjectView parts={parts} onReport={setReport} />}
    {sharing && versions && <ChatShare workspaceId={workspaceId} pageId={data.page_id} versions={versions} onClose={() => setSharing(false)} />}
  </ArtifactFrame>
}

/** Opens the section a chat card asked for, and lets the viewer open History or uncover the preview. */
function DrawerControl({ target, drawer }: { target: ArtifactViewerTarget; drawer: React.RefObject<Drawer | null> }) {
  const frame = useArtifactFrame()
  const openDrawer = frame?.openDrawer
  const layout = frame?.layout
  React.useEffect(() => {
    drawer.current = section => { if (section) openDrawer?.(section); else if (layout !== "desktop") openDrawer?.(null) }
    return () => { drawer.current = null }
  }, [drawer, openDrawer, layout])
  const marker = React.useRef<HTMLSpanElement>(null)
  // Every press on a card is a new target, so asking again reopens a drawer the person closed.
  React.useEffect(() => {
    const section = target.tab === "versions" ? "history" : target.tab === "comments" ? "comments" : null
    openDrawer?.(section)
    if (!section) return
    const focus = requestAnimationFrame(() => marker.current?.closest("[data-artifact-frame]")
      ?.querySelector<HTMLElement>(`[data-pane="${section}"] [role="region"]`)?.focus({ preventScroll: true }))
    return () => cancelAnimationFrame(focus)
  }, [target, openDrawer])
  return <span ref={marker} hidden />
}

/** The Artifacts share dialog; who may open the artifact is read only when someone asks to share it. */
function ChatShare({ workspaceId, pageId, versions, onClose }: { workspaceId: string; pageId: string; versions: ShareVersionState; onClose: () => void }) {
  const { page, error } = usePage(workspaceId, `@${pageId}`)
  if (!page) return error ? <div role="alert" className="absolute inset-x-3 bottom-3 z-20 flex flex-wrap items-center gap-2 rounded-card border bg-card p-3 text-sm shadow-md">
    <span className="min-w-0 flex-1">Sharing could not be opened. Open the artifact in Artifacts to share it.</span>
    <Button type="button" variant="ghost" size="sm" className="coarse:min-h-[44px]" onClick={onClose}>Dismiss</Button>
  </div> : null
  return <ShareDialog workspaceId={workspaceId} item={{ ...libraryItems([page])[0], projectBacked: true, sharedVersion: versions.shared || null }} versions={versions} open onOpenChange={open => { if (!open) onClose() }} />
}
