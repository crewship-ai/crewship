"use client"

import * as React from "react"
import Link from "next/link"
import { Code2, MessageSquarePlus, Monitor, RotateCw, ShieldCheck, Smartphone, Tablet, User, Database, ZoomIn, ZoomOut, type LucideIcon } from "lucide-react"
import { DropdownMenu, DropdownMenuContent, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { cn } from "@/lib/utils"
import type { ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import { StaticViewNote, staticReason } from "@/components/features/chat/artifact-context/viewer/static-view-note"
import { ArtifactSlot, ArtifactTool, useArtifactFrame } from "../../frame"
import { FullScreenTool, ProjectDrawer, ScreenMenu, VersionMenu, useKindReport, type KindReport } from "../project-parts"
import { appCapabilities, appFrameStatus, type AppCapability } from "./app-status"

export type AppDevice = "desktop" | "tablet" | "phone"
export const APP_DEVICES: { id: AppDevice; label: string; icon: LucideIcon; width: number | null }[] = [
  { id: "desktop", label: "Desktop · full width", icon: Monitor, width: null },
  { id: "tablet", label: "Tablet · 820", icon: Tablet, width: 820 },
  { id: "phone", label: "Phone · 390", icon: Smartphone, width: 390 },
]
export const APP_ZOOMS = [50, 75, 100, 125] as const
export type AppZoom = "fit" | typeof APP_ZOOMS[number]

const CAP_ICON: Record<AppCapability["id"], LucideIcon> = { user: User, data: Database, actions: ShieldCheck }

/** The chips in the view slot: what a running App may use. */
export function CapabilityChips({ capabilities }: { capabilities: AppCapability[] }) {
  const chip = "inline-flex h-6 items-center gap-1 rounded-full border bg-background px-2 text-xs text-muted-foreground"
  return <>
    <span className="inline-flex items-center gap-1 px-1 text-xs text-muted-foreground"><ShieldCheck aria-hidden className="size-3" />Uses</span>
    {capabilities.map(capability => {
      const Icon = CAP_ICON[capability.id]
      return <span key={capability.id} className={chip} title={capability.detail} aria-label={`${capability.label}: ${capability.detail}`}><Icon aria-hidden className="size-3" />{capability.label}</span>
    })}
  </>
}

/** Device width and zoom of the preview frame; the phone layout always fills the width. */
export function deviceStyle(device: AppDevice, zoom: AppZoom, phoneLayout: boolean): React.CSSProperties {
  if (phoneLayout) return {}
  const width = APP_DEVICES.find(entry => entry.id === device)?.width
  return { ...(width ? { width, maxWidth: "100%" } : {}), ...(zoom === "fit" ? {} : { zoom: zoom / 100 }) }
}

export const stepZoom = (zoom: AppZoom, step: 1 | -1): AppZoom => {
  const index = zoom === "fit" ? APP_ZOOMS.indexOf(100) : APP_ZOOMS.indexOf(zoom)
  return APP_ZOOMS[Math.max(0, Math.min(APP_ZOOMS.length - 1, index + step))]
}

/**
 * One App, edge to edge under one band of controls: view (version, page,
 * what a running App uses) on the left, output (Comment, preview size, Reload, full
 * screen, edit source) on the right, and the comment queue, history and
 * Propose in the drawer. An app whose own code cannot run here shows its
 * inert static view with the reason, never an empty stage. Only controls with a
 * backend path appear; there is no Source or Compare view and no export yet.
 */
export function AppProjectView({ parts, onReport }: { parts: ArtifactViewerParts; onReport?: (report: KindReport | null) => void }) {
  const frame = useArtifactFrame()
  const phone = frame?.layout === "phone"
  const [device, setDevice] = React.useState<AppDevice>("desktop")
  const [zoom, setZoom] = React.useState<AppZoom>("fit")
  const [reloads, setReloads] = React.useState(0)
  const stage = React.useRef<HTMLDivElement>(null)
  const { data, version } = parts
  const capabilities = appCapabilities(data.interactive, parts.canWrite && !version.viewingOld)
  const gate = staticReason(parts)
  useKindReport(onReport, {
    status: gate && !version.viewingOld ? { key: "readonly", label: "Static view", detail: gate } : appFrameStatus({ interactive: data.interactive, canWrite: parts.canWrite, canComment: parts.canComment, viewingOld: version.viewingOld, shown: version.shown }),
    canEdit: parts.canWrite && parts.maySend,
    canWrite: parts.canWrite,
  })

  const sizeLabel = `${APP_DEVICES.find(entry => entry.id === device)!.label}${zoom === "fit" ? "" : ` · ${zoom} %`}`
  return <div ref={stage} data-app-stage data-device={phone ? "phone" : device} className="@container flex min-h-0 flex-1 flex-col bg-background">
    {/* The frame's controls float in this band, so they never cover the app itself. */}
    <div aria-hidden data-app-band className={cn("shrink-0", phone ? "h-[68px]" : "h-14 coarse:h-[68px]")} />
    <div className="grid w-full shrink-0 gap-2 px-3 pb-2 empty:hidden">
      {parts.banners}{parts.select.hint}
      {gate && <StaticViewNote noun="app" reason={gate} />}
    </div>
    <div className="flex min-h-0 flex-1 justify-center">
      <div data-app-frame style={deviceStyle(device, zoom, phone)}
        className={cn("relative flex min-h-0 w-full min-w-0 flex-col overflow-hidden", !phone && device !== "desktop" && "border-x")}>
        <div key={reloads} ref={parts.canvasRef} className="relative min-h-0 flex-1 bg-background">{gate ? parts.staticPreview : parts.preview}</div>
        {/* The composer floats over the preview on a wide stage and follows it on a narrow one. */}
        {parts.pinCard}
      </div>
    </div>

    <ArtifactSlot name="view" label="View">
      <VersionMenu parts={parts} />
      <ScreenMenu parts={parts} />
      {parts.share}
      {/* Only a running App has something to declare; on a narrow stage its status chip says it alone. */}
      {!gate && capabilities.length > 0 && <div role="group" aria-label="Capabilities" className="hidden items-center gap-1 px-1 min-[1440px]:flex">
        <CapabilityChips capabilities={capabilities} />
        {!parts.select.on && !data.interactive?.development_same_origin && <span className="inline-flex shrink-0 items-center gap-1 text-xs text-muted-foreground" title="Own origin. No access to your Crewship session, cookies or credentials."><ShieldCheck aria-hidden className="size-3" />Runs isolated</span>}
      </div>}
    </ArtifactSlot>
    <ArtifactSlot name="output" label="Output">
      {parts.select.available && <ArtifactTool icon={MessageSquarePlus} label={parts.select.on ? "Stop selecting" : "Add a comment"} text={phone ? undefined : "Comment"} on={parts.select.on} onClick={parts.select.toggle} />}
      {!phone && <DropdownMenu>
        <DropdownMenuTrigger asChild><ArtifactTool icon={APP_DEVICES.find(entry => entry.id === device)!.icon} label={`Preview size: ${sizeLabel}`} /></DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-52">
          <DropdownMenuRadioGroup value={device} onValueChange={value => setDevice(value as AppDevice)}>
            {APP_DEVICES.map(entry => <DropdownMenuRadioItem key={entry.id} value={entry.id}>{entry.label}</DropdownMenuRadioItem>)}
          </DropdownMenuRadioGroup>
          <DropdownMenuSeparator />
          <DropdownMenuRadioGroup value={String(zoom)} onValueChange={value => setZoom(value === "fit" ? "fit" : Number(value) as AppZoom)}>
            <DropdownMenuRadioItem value="fit">Fit</DropdownMenuRadioItem>
            {APP_ZOOMS.map(step => <DropdownMenuRadioItem key={step} value={String(step)}>{step} %</DropdownMenuRadioItem>)}
          </DropdownMenuRadioGroup>
        </DropdownMenuContent>
      </DropdownMenu>}
      <ArtifactTool icon={RotateCw} label="Reload app" onClick={() => setReloads(count => count + 1)} />
      <FullScreenTool target={stage} />
      {parts.editSourceHref && <Link href={parts.editSourceHref} aria-label="Edit source" title="Edit source"
        className="inline-flex h-[30px] min-w-[30px] items-center justify-center rounded-[var(--radius-row)] px-[7px] text-muted-foreground hover:bg-accent hover:text-foreground coarse:min-h-[44px] coarse:min-w-[44px]"><Code2 aria-hidden className="size-4" /></Link>}
    </ArtifactSlot>
    <ProjectDrawer parts={parts} />
  </div>
}
