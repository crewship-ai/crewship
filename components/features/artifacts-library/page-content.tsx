"use client"

import * as React from "react"
import { Maximize2 } from "lucide-react"
import { usePage } from "@/hooks/use-pages"
import type { PanelState } from "@/components/features/pages/panels/types"
import { cn } from "@/lib/utils"
import { PageApplicationView } from "@/components/features/pages/page-application"
import { PageView } from "@/components/features/pages/page-view"
import { PageRulesWaiting } from "@/components/features/pages/page-rules-on-hold"
import { ArtifactHeader, ArtifactTool, useArtifactFrame, useFrameMenu } from "./frame"
import { usePreviewSize } from "./kinds/app/app-view"
import type { FrameStatus } from "./frame/status"
import { capabilityNote, type AppCapability } from "./kinds/app/app-status"
import { useFullScreen, useKindReport, type KindReport } from "./kinds/project-parts"

/** A published Pages application: its panels' routine actions, each confirmed by the viewer and checked by the server. */
export const PAGE_APPLICATION_CAPABILITIES: AppCapability[] = [
  { id: "actions", label: "Actions", detail: "Reads its panels and runs the routine actions they declare. Each action asks you first, and the server checks it." },
]

/** The state of a Page's panels, said once in the header. Null while it is not known. */
export function pageStatus(states: readonly PanelState[] | undefined): FrameStatus | null {
  if (!states?.length) return null
  const count = (state: PanelState) => states.filter(entry => entry === state).length
  const some = (n: number) => n === states.length ? "All panels" : `${n} of ${states.length} panels`
  const failed = count("failed"), stale = count("stale"), waiting = count("never_produced")
  if (failed) return { key: "stale", label: "Refresh failed", detail: `${some(failed)} failed to refresh.${stale ? ` ${some(stale)} ${stale === 1 ? "has" : "have"} old data.` : ""} Each panel shows when it was last updated.` }
  if (stale) return { key: "stale", label: "Stale", detail: `${some(stale)} ${stale === 1 && states.length > 1 ? "is" : "are"} past the refresh window. The values are the last ones received, and each panel shows how old they are.` }
  if (waiting === states.length) return { key: "fixed", label: "No data yet", detail: "Nothing has sent data to these panels yet." }
  if (waiting) return { key: "fixed", label: "Waiting for data", detail: `${some(waiting)} ${waiting === 1 ? "has" : "have"} no data yet. The others are current.` }
  return { key: "live", label: "Current", detail: "Every panel was updated within its refresh window." }
}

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
  const short = (frame?.headerRoom ?? "full") !== "full"
  const [running, setRunning] = React.useState(false)
  const size = usePreviewSize(phone)
  const stage = React.useRef<HTMLDivElement>(null)
  const fullScreen = useFullScreen(stage)
  useFrameMenu("page", running ? [...(short && fullScreen ? [{ id: "full-screen", label: "Open full screen", icon: Maximize2, onSelect: fullScreen }] : []), ...size.menu] : [])
  const canWrite = detail.raw != null && detail.raw.can_edit !== false
  useKindReport(onReport, { status: running ? { key: "live", label: "Running", detail: `The application runs isolated on its own origin. ${capabilityNote(PAGE_APPLICATION_CAPABILITIES)}` } : pageStatus(detail.page?.panels?.map(panel => panel.snapshot.state)), canEdit: false, canWrite })
  const view = <PageView page={detail.page} slug={slug} loading={detail.loading} error={detail.error} notFound={detail.notFound}
    onBack={onBack} backLabel="All artifacts" workspaceId={workspaceId} live={detail.live} mayEdit={canWrite} hosted />
  const loaded = detail.page && !detail.loading && !detail.error && !detail.accessDenied
  return <div className="relative flex min-h-[520px] flex-1 flex-col overflow-hidden">
    <div className={cn("flex min-h-0 flex-1 flex-col", running && "items-center")}>
      {loaded && <PageRulesWaiting page={detail.raw} />}
      <div ref={stage} data-app-frame={running ? "" : undefined} style={running ? size.style : undefined}
        className={cn("flex min-h-0 w-full flex-1 flex-col overflow-hidden", running && !phone && size.device !== "desktop" && "border-x")}>
        {loaded ? <PageApplicationView workspaceId={workspaceId} slug={slug} page={detail.raw} fallback={view} onAvailableChange={setRunning} /> : view}
      </div>
    </div>
    {running && fullScreen && !short && <ArtifactHeader place="tools"><ArtifactTool icon={Maximize2} label="Open full screen" onClick={fullScreen} /></ArtifactHeader>}
  </div>
}
