"use client"

import * as React from "react"
import { Monitor, RotateCw, Smartphone, Tablet, type LucideIcon } from "lucide-react"
import type { ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import { staticReason, staticStatus, StaticViewNote } from "@/components/features/chat/artifact-context/viewer/static-view-note"
import { useArtifactFrame, type FrameAction, type FrameStatus } from "../../frame"
import { PageStage, ProjectDrawer, ProjectHeader, shareState, useKindReport, type KindReport } from "../project-parts"
import { isAppKit } from "@/lib/pages/app-kit/check"
import { parseDashboardManifest } from "@/lib/pages/artifact-dashboard"
import { useAppData, type AppData } from "./app-data"
import { appCapabilities, appFrameStatus, capabilityNote } from "./app-status"

export type AppDevice = "desktop" | "tablet" | "phone"
export const APP_DEVICES: { id: AppDevice; label: string; icon: LucideIcon; width: number | null }[] = [
  { id: "desktop", label: "Desktop · full width", icon: Monitor, width: null },
  { id: "tablet", label: "Tablet · 820", icon: Tablet, width: 820 },
  { id: "phone", label: "Phone · 390", icon: Smartphone, width: 390 },
]
export const APP_ZOOMS = [50, 75, 100, 125] as const
export type AppZoom = "fit" | typeof APP_ZOOMS[number]

/** Device width and zoom of the preview frame; the phone layout always fills the width. */
export function deviceStyle(device: AppDevice, zoom: AppZoom, phoneLayout: boolean): React.CSSProperties {
  if (phoneLayout) return {}
  const width = APP_DEVICES.find(entry => entry.id === device)?.width
  return { ...(width ? { width, maxWidth: "100%" } : {}), ...(zoom === "fit" ? {} : { zoom: zoom / 100 }) }
}

/** Device width and zoom of the open page, chosen in the frame's menu; a phone always fills the width and has no choice. */
export function usePreviewSize(phone: boolean): { device: AppDevice; style: React.CSSProperties; menu: FrameAction[] } {
  const [device, setDevice] = React.useState<AppDevice>("desktop")
  const [zoom, setZoom] = React.useState<AppZoom>("fit")
  const current = APP_DEVICES.find(entry => entry.id === device)!
  return { device, style: deviceStyle(device, zoom, phone), menu: phone ? [] : [{
    id: "preview-size", label: `Preview size: ${current.label}${zoom === "fit" ? "" : ` · ${zoom} %`}`, icon: current.icon, items: [
      ...APP_DEVICES.map(entry => ({ id: entry.id, label: entry.label, icon: entry.icon, checked: entry.id === device, onSelect: () => setDevice(entry.id) })),
      ...(["fit", ...APP_ZOOMS] as AppZoom[]).map((step, index) => ({ id: String(step), label: step === "fit" ? "Fit" : `${step} %`, checked: step === zoom, separated: index === 0, onSelect: () => setZoom(step) })),
    ],
  }] }
}

/**
 * One App: its page from the header down, with nothing of ours over it. The
 * header carries the version, Comment and full screen; its pages, preview
 * size and Reload are in the frame's menu, and the comment queue, history and
 * Propose in the drawer. An app whose own code cannot run here shows its
 * inert view and the chip says why. Only controls with a backend path appear.
 * An app that declares data collections also says how old its data is and lists its Sources.
 */
export function AppProjectView({ workspaceId, parts, onReport }: AppViewProps & { workspaceId: string }) {
  const files = parts.data.manifest.files
  const declares = React.useMemo(() => parseDashboardManifest(files) !== null, [files])
  return declares ? <AppWithData workspaceId={workspaceId} parts={parts} onReport={onReport} /> : <AppStage parts={parts} onReport={onReport} />
}

interface AppViewProps { parts: ArtifactViewerParts; onReport?: (report: KindReport | null) => void }

function AppWithData({ workspaceId, ...props }: AppViewProps & { workspaceId: string }) {
  return <AppStage {...props} data={useAppData(workspaceId, props.parts)} />
}

/** The chip of an app with data: the data's state, then what is true of the app itself. A page that cannot run shows none of its data, so the chip says nothing about it; Sources still does. */
function withData(own: FrameStatus | null, inert: boolean, viewingOld: boolean, { status, pending }: AppData): FrameStatus | null {
  if (inert) return own
  if (!status) return pending ? null : own
  // The data's own line already names an older version.
  return own?.detail && !viewingOld ? { ...status, detail: `${status.detail ?? ""} ${own.detail}`.trim() } : status
}

function AppStage({ parts, onReport, data: appData }: AppViewProps & { data?: AppData }) {
  const phone = useArtifactFrame()?.layout === "phone"
  const size = usePreviewSize(phone)
  const [reloads, setReloads] = React.useState(0)
  const page = React.useRef<HTMLDivElement>(null)
  const { data, version } = parts
  const gate = staticReason(parts)
  const inert = gate ? staticStatus(gate) : null
  const own = inert && !version.viewingOld ? inert
    : appFrameStatus({ interactive: data.interactive, canWrite: parts.canWrite, canComment: parts.canComment, viewingOld: version.viewingOld, shown: version.shown })
  // An older version keeps its own label and still says why its buttons do nothing.
  const appStatus = own && inert && own !== inert ? { ...own, detail: `${own.detail} ${inert.detail}` } : own
  const status = appData ? withData(appStatus, inert !== null, version.viewingOld, appData) : appStatus
  const uses = gate ? "" : capabilityNote(appCapabilities(data.interactive, parts.canWrite && !version.viewingOld))
  useKindReport(onReport, {
    status: status && uses ? { ...status, detail: [status.detail, uses].filter(Boolean).join(" ") } : status,
    canEdit: parts.canWrite && parts.maySend, canWrite: parts.canWrite, blocks: isAppKit(data.manifest), version: version.shown, share: shareState(parts),
  })
  return <>
    <PageStage parts={parts} page={page} note={gate && <StaticViewNote reason={gate} />} frameStyle={size.style} frameClass={!phone && size.device !== "desktop" ? "border-x" : undefined} data-app-stage="" data-device={phone ? "phone" : size.device}>
      <div key={reloads} ref={parts.canvasRef} className="relative min-h-0 flex-1 bg-background">{gate ? parts.staticPreview : parts.preview}</div>
    </PageStage>
    <ProjectHeader parts={parts} page={page} actions={[...size.menu, { id: "reload", label: "Reload page", icon: RotateCw, onSelect: () => setReloads(count => count + 1) }]} />
    {appData?.sources}
    <ProjectDrawer parts={parts} />
  </>
}
