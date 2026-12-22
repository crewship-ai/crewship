"use client"

import { useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { fetchArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import type { ArtifactProjectSnapshot } from "@/components/features/chat/artifact-context/projects/types"
import { ArtifactPreviewFrame } from "@/components/features/chat/artifact-context/viewer/artifact-preview-frame"
import { screenLabels } from "@/components/features/chat/artifact-context/viewer/element-select"
import { KindThumb } from "./kind-thumb"
import { useSessionSafe } from "@/hooks/use-auth"
import { cn } from "@/lib/utils"

const nothing = () => {}

/** Less text than this, and the page is drawn by its own code: without it the card would be blank. */
const READABLE = 24

function textLength(html: string): number {
  const { body } = new DOMParser().parseFromString(html, "text/html")
  body.querySelectorAll("script,style,template,noscript,[hidden]").forEach(node => node.remove())
  return (body.textContent ?? "").replace(/\s+/g, "").length
}

/** Their pages are filled from data or by the viewer: alone they are empty, so they are never shown as the content. */
const FILLED_LATER = new Set(["dashboard.json", "deck.json"])

/** The page a project opens on, when it has something to show without running code; null otherwise. */
export function firstPage(project: Pick<ArtifactProjectSnapshot, "manifest">): { path: string; screens: string[]; html: string } | null {
  const { files, entrypoint } = project.manifest
  if (files.some(file => FILLED_LATER.has(file.path))) return null
  const screens = [...screenLabels(project.manifest).keys()]
  const path = screens.includes(entrypoint) ? entrypoint : screens[0]
  const html = files.find(file => file.path === path)?.content
  return path && html && textLength(html) >= READABLE ? { path, screens, html } : null
}

/**
 * An App's own first page inside a card, scaled down. It is the static view:
 * the same sandbox, which removes the author's code, and it takes no click or
 * focus. It is read with the reader's own access, only while the card is on
 * the screen. A page that is empty without its code or data keeps the drawing;
 * a deck gets the Slides one, which the catalog could not tell from an App.
 */
export function AppPreview({ workspaceId, pageRef, revision, fallback, className }: {
  workspaceId: string; pageRef: string; /** Changes when the content does. */ revision?: string; fallback: ReactNode; className?: string
}) {
  const frame = useRef<HTMLDivElement>(null)
  const [seen, setSeen] = useState(false)
  useEffect(() => {
    if (!frame.current || typeof IntersectionObserver === "undefined") return
    const observer = new IntersectionObserver(entries => { const last = entries.at(-1); if (last) setSeen(last.isIntersecting) }, { rootMargin: "120px" })
    observer.observe(frame.current)
    return () => observer.disconnect()
  }, [])
  return <div ref={frame} aria-hidden="true" data-app-preview="" className={cn("relative aspect-[16/10] overflow-hidden", className)}>
    {fallback}
    {seen && <FirstPage workspaceId={workspaceId} pageRef={pageRef} revision={revision} />}
  </div>
}

function FirstPage({ workspaceId, pageRef, revision }: { workspaceId: string; pageRef: string; revision?: string }) {
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const { data } = useQuery({
    queryKey: ["artifact-card-preview", workspaceId, userId, pageRef, revision],
    enabled: Boolean(workspaceId && userId),
    queryFn: ({ signal }) => fetchArtifactProject(workspaceId, pageRef, undefined, signal),
    // A new version changes `revision`; a card that left the screen drops its content.
    retry: false, staleTime: Infinity, gcTime: 0, refetchOnWindowFocus: false,
  })
  const page = useMemo(() => data ? firstPage(data) : null, [data])
  if (data?.manifest.files.some(file => file.path === "deck.json")) return <KindThumb kind="slides" className="absolute inset-0 aspect-auto" />
  if (!data || !page) return null
  // Laid out at four times the card's width and scaled back, so the page keeps its desktop look.
  return <div inert className="pointer-events-none absolute left-0 top-0 h-[400%] w-[400%] origin-top-left scale-25">
    <ArtifactPreviewFrame title="" html={page.html} files={data.manifest.files} path={page.path} screens={page.screens} selectMode={false} onSelect={nothing} onNavigate={nothing}
      versionFiles={{ workspaceId, slug: pageRef, version: data.manifest.version, files: data.attached_files, onRefused: nothing }} />
  </div>
}
