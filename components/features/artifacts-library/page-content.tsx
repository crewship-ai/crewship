"use client"

import * as React from "react"
import { Maximize2 } from "lucide-react"
import { usePage } from "@/hooks/use-pages"
import { cn } from "@/lib/utils"
import { PageApplicationView } from "@/components/features/pages/page-application"
import { PageView } from "@/components/features/pages/page-view"
import { ArtifactHeader, ArtifactTool, useArtifactFrame, useFrameMenu } from "./frame"
import { usePreviewSize } from "./kinds/app/app-view"
import { capabilityNote, type AppCapability } from "./kinds/app/app-status"
import { useFullScreen, useKindReport, type KindReport } from "./kinds/project-parts"

/** A published Pages application: its panels' routine actions, each confirmed by the viewer and checked by the server. */
export const PAGE_APPLICATION_CAPABILITIES: AppCapability[] = [
  { id: "actions", label: "Actions", detail: "Reads its panels and runs the routine actions they declare. Each action asks you first, and the server checks it." },
]

/**
 * A Page's content inside its Artifacts detail: the same application and
 * panel views Pages draws, read by the immutable page ID so a renamed or
 * reassigned slug never shows another page. A running application gets the
 * header and menu of an App (full screen, preview size; what it uses is in its status).
 */
export function ArtifactPageContent({ workspaceId, pageId, onBack, onReport }: { workspaceId: string; pageId: string; onBack: () => void; onReport?: (report: KindReport | null) => void }) {
  const slug = "@" + pageId
  const detail = usePage(workspaceId, slug)
  const frame = useArtifactFrame()
  const phone = frame?.layout === "phone"
  const [running, setRunning] = React.useState(false)
  const size = usePreviewSize(phone)
  const stage = React.useRef<HTMLDivElement>(null)
  const fullScreen = useFullScreen(stage)
  useFrameMenu("page", running ? [...(phone && fullScreen ? [{ id: "full-screen", label: "Open full screen", icon: Maximize2, onSelect: fullScreen }] : []), ...size.menu] : [])
  useKindReport(onReport, { status: running ? { key: "live", label: "Running", detail: `The application runs isolated on its own origin. ${capabilityNote(PAGE_APPLICATION_CAPABILITIES)}` } : null, canEdit: false, canWrite: detail.raw != null && detail.raw.can_edit !== false })
  const view = <PageView page={detail.page} slug={slug} loading={detail.loading} error={detail.error} notFound={detail.notFound}
    onBack={onBack} backLabel="All artifacts" workspaceId={workspaceId} live={detail.live} hosted />
  const loaded = detail.page && !detail.loading && !detail.error && !detail.accessDenied
  return <div className="relative flex min-h-[520px] flex-1 flex-col overflow-hidden">
    <div className={cn("flex min-h-0 flex-1 flex-col", running && "items-center")}>
      <div ref={stage} data-app-frame={running ? "" : undefined} style={running ? size.style : undefined}
        className={cn("flex min-h-0 w-full flex-1 flex-col overflow-hidden", running && !phone && size.device !== "desktop" && "border-x")}>
        {loaded ? <PageApplicationView workspaceId={workspaceId} slug={slug} page={detail.raw} fallback={view} onAvailableChange={setRunning} /> : view}
      </div>
    </div>
    {running && fullScreen && <ArtifactHeader place="tools"><ArtifactTool icon={Maximize2} label="Open full screen" onClick={fullScreen} /></ArtifactHeader>}
  </div>
}
