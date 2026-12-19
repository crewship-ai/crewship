"use client"

import { useEffect, useMemo, useState } from "react"

import { ArtifactRequestError, fetchArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import type { ArtifactManifest } from "@/components/features/chat/artifact-context/projects/types"
import { ArtifactPreviewFrame } from "@/components/features/chat/artifact-context/viewer/artifact-preview-frame"
import { screenLabels } from "@/components/features/chat/artifact-context/viewer/element-select"

// The full viewer also loads comments, libraries, data and local drafts.
// Guests have only the current shared manifest. Keep that read uncached and
// use the existing sandbox for self-contained HTML screens.
export function SharedArtifactPreview({ workspaceId, id, name, version, onDenied }: {
  workspaceId: string
  id: string
  name: string
  version: number
  onDenied: (id: string, version: number) => void
}) {
  const [view, setView] = useState<ArtifactManifest | "loading" | "unavailable" | "unsupported" | "interactive">("loading")
  useEffect(() => {
    const controller = new AbortController()
    const { signal } = controller
    void fetchArtifactProject(workspaceId, "@" + id, version, signal).then(project => {
      if (signal.aborted) return
      if (project.page_id !== id || project.shared_version !== version || project.manifest.version !== version) {
        onDenied(id, version)
        return
      }
      // These previews need a separate runtime or a typed server projection
      // that the Guest grant does not include.
      if (project.artifact_kind === "slides" || project.manifest.files.some(file => file.path === "deck.json")) {
        setView("unsupported")
        return
      }
      if (project.interactive || project.manifest.files.some(file => file.path === "interactive.json")) {
        setView("interactive")
        return
      }
      setView(project.manifest)
    }).catch(error => {
      if (signal.aborted) return
      if (error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status)) onDenied(id, version)
      else setView("unavailable")
    })
    return () => controller.abort()
  }, [workspaceId, id, version, onDenied])

  if (view === "loading") return <p role="status" className="text-sm text-muted-foreground">Opening shared version…</p>
  if (view === "unavailable") return <p role="alert" className="text-sm">The preview could not be loaded. Select Check again to retry.</p>
  if (view === "interactive") return <p role="status" className="rounded-card border p-4 text-sm text-muted-foreground">Version {version} is shared with you. Guests can’t preview interactive apps.</p>
  if (view === "unsupported") return <PreviewUnavailable />
  return <SharedScreens manifest={view} name={name} />
}

function PreviewUnavailable() {
  return <p role="status" className="rounded-card border p-4 text-sm text-muted-foreground">This artifact has no preview available for guests.</p>
}

function SharedScreens({ manifest, name }: { manifest: ArtifactManifest; name: string }) {
  const labels = useMemo(() => screenLabels(manifest), [manifest])
  const screens = useMemo(() => [...labels.keys()], [labels])
  const [path, setPath] = useState(screens[0])
  const screen = manifest.files.find(file => file.path === path)
  if (!screen) return <PreviewUnavailable />
  return <div className="grid min-w-0 gap-2">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <span className="text-sm text-muted-foreground">Read only · Version {manifest.version}</span>
      {screens.length > 1 && <select aria-label="Screen" className="max-w-full rounded-md border bg-background px-2 py-1 text-sm coarse:min-h-[44px]" value={path} onChange={event => setPath(event.target.value)}>
        {screens.map(file => <option key={file} value={file}>{labels.get(file)}</option>)}
      </select>}
    </div>
    <div className="h-[60dvh] min-h-60 overflow-hidden rounded-card border">
      <ArtifactPreviewFrame title={`Preview of ${name}`} path={path} screens={screens} files={manifest.files}
        html={screen.content} selectMode={false} onSelect={() => {}} onNavigate={setPath} />
    </div>
  </div>
}
