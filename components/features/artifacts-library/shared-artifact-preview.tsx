"use client"

import dynamic from "next/dynamic"
import { useEffect, useMemo, useState } from "react"

import { ArtifactRequestError, fetchArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import type { ArtifactManifest, ArtifactProjectSnapshot } from "@/components/features/chat/artifact-context/projects/types"
import { ArtifactPreviewFrame } from "@/components/features/chat/artifact-context/viewer/artifact-preview-frame"
import { hasOwnCode, StaticViewNote } from "@/components/features/chat/artifact-context/viewer/static-view-note"
import type { VersionFilesSource } from "@/components/features/chat/artifact-context/viewer/use-version-files"
import { screenLabels } from "@/components/features/chat/artifact-context/viewer/element-select"
import { checkApp, isAppKit } from "@/lib/pages/app-kit/check"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

const AppKitView = dynamic(() => import("@/components/features/app-kit/app-kit-view"), { ssr: false })

// The full viewer also loads comments, libraries, data and local drafts.
// Guests have only the current shared manifest. Keep that read uncached and
// use the existing sandbox for self-contained HTML screens.
export function SharedArtifactPreview({ workspaceId, id, name, version, onDenied, full = false }: {
  workspaceId: string
  id: string
  name: string
  version: number
  onDenied: (id: string, version: number) => void
  /** The preview is the whole screen of a short address, not a card among others. */
  full?: boolean
}) {
  const [view, setView] = useState<ArtifactProjectSnapshot | "loading" | "unavailable" | "unsupported">("loading")
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    const controller = new AbortController()
    const { signal } = controller
    void fetchArtifactProject(workspaceId, "@" + id, version, signal).then(project => {
      if (signal.aborted) return
      if (project.page_id !== id || project.shared_version !== version || project.manifest.version !== version) {
        onDenied(id, version)
        return
      }
      // Slides need a typed server projection that the Guest grant does not include.
      if (!isAppKit(project.manifest) && (project.artifact_kind === "slides" || project.manifest.files.some(file => file.path === "deck.json"))) {
        setView("unsupported")
        return
      }
      setView(project)
    }).catch(error => {
      if (signal.aborted) return
      if (error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status)) onDenied(id, version)
      else setView("unavailable")
    })
    return () => controller.abort()
  }, [workspaceId, id, version, onDenied, attempt])

  // A refused file asks again whether this version is still shared, before the next directory read does.
  const recheck = () => void fetchArtifactProject(workspaceId, "@" + id, version).then(project => {
    if (project.page_id !== id || project.shared_version !== version) onDenied(id, version)
  }, error => { if (error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status)) onDenied(id, version) })

  if (view === "loading") return <p role="status" className="text-sm text-muted-foreground">Opening shared version…</p>
  // The guest's catalog has its own Check again; a short address has only this.
  if (view === "unavailable" && full) return <div role="alert" className="grid h-full place-content-center justify-items-center gap-3 p-6 text-sm">
    <p>This page could not be loaded.</p>
    <Button type="button" size="sm" onClick={() => { setView("loading"); setAttempt(count => count + 1) }}>Try again</Button>
  </div>
  if (view === "unavailable") return <p role="alert" className="text-sm">The preview could not be loaded. Select Check again to retry.</p>
  if (view === "unsupported") return <PreviewUnavailable />
  const versionFiles = { workspaceId, slug: "@" + id, version, files: view.attached_files, onRefused: recheck }
  if (isAppKit(view.manifest)) return <SharedApp manifest={view.manifest} pageId={id} versionFiles={versionFiles} full={full} />
  return <SharedScreens manifest={view.manifest} name={name} versionFiles={versionFiles} full={full} />
}

function PreviewUnavailable() {
  return <p role="status" className="rounded-card border p-4 text-sm text-muted-foreground">This artifact has no preview available for guests.</p>
}

function SharedApp({ manifest, pageId, versionFiles, full }: { manifest: ArtifactManifest; pageId: string; versionFiles: VersionFilesSource; full: boolean }) {
  const check = useMemo(() => checkApp(manifest.files), [manifest])
  const [screen, setScreen] = useState("")
  const app = <AppKitView guest check={check} pageId={pageId} files={manifest.files} source={versionFiles} screen={screen} onScreen={setScreen} />
  return <div className={full ? "flex h-full min-w-0 flex-col gap-2 p-2" : "grid min-w-0 gap-2"}>
    <span className="text-sm text-muted-foreground">Read only · Version {manifest.version}</span>
    <p className="text-sm">You can view this App. You can’t submit answers here.</p>
    <div className={full ? "relative min-h-0 flex-1 overflow-hidden" : "relative h-[70dvh] min-h-60 overflow-hidden rounded-card border"}>{app}</div>
  </div>
}

function SharedScreens({ manifest, name, versionFiles, full }: { manifest: ArtifactManifest; name: string; versionFiles: VersionFilesSource; full: boolean }) {
  const labels = useMemo(() => screenLabels(manifest), [manifest])
  const screens = useMemo(() => [...labels.keys()], [labels])
  const [path, setPath] = useState(screens[0])
  const screen = manifest.files.find(file => file.path === path)
  if (!screen) return <PreviewUnavailable />
  const inert = manifest.files.some(file => file.path === "interactive.json") || hasOwnCode(manifest.files)
  return <div className={full ? "flex h-full min-w-0 flex-col gap-2 p-2" : "grid min-w-0 gap-2"}>
    <div className="flex flex-wrap items-center justify-between gap-2">
      <span className="text-sm text-muted-foreground">Read only · Version {manifest.version}</span>
      {screens.length > 1 && <select aria-label="Screen" className="max-w-full rounded-md border bg-background px-2 py-1 text-sm coarse:min-h-[44px]" value={path} onChange={event => setPath(event.target.value)}>
        {screens.map(file => <option key={file} value={file}>{labels.get(file)}</option>)}
      </select>}
    </div>
    {inert && <StaticViewNote />}
    <div className={cn("relative min-h-60 overflow-hidden rounded-card border", full ? "flex-1" : "h-[60dvh]")}>
      <ArtifactPreviewFrame versionFiles={versionFiles} title={`Preview of ${name}`} path={path} screens={screens} files={manifest.files}
        html={screen.content} selectMode={false} onSelect={() => {}} onNavigate={setPath} />
    </div>
  </div>
}
