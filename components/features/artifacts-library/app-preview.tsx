"use client"

import { useMemo } from "react"
import type { AppPagePreview } from "@/hooks/use-content-preview"
import { ArtifactPreviewFrame } from "@/components/features/chat/artifact-context/viewer/artifact-preview-frame"
import { projectPath } from "@/lib/pages/version-files"

const nothing = () => {}

/** Less text than this, and the page is drawn by its own code: without it the card would be blank. */
const READABLE = 24

/**
 * The page with its own pictures written into it, or null when it has nothing
 * to show without running code. A page that cannot be read this way is null
 * too: a card never fails because of what is inside it.
 */
export function readablePage({ entrypoint, files, images }: AppPagePreview): string | null {
  const html = files.find(file => file.path === entrypoint)?.content
  if (!html) return null
  try {
    const doc = new DOMParser().parseFromString(html, "text/html")
    // From the prototype: a form or an image may carry the name of a method.
    const all = (selector: string) => [...Document.prototype.querySelectorAll.call(doc, selector)]
    const pictures = new Map(images.map(image => [image.path, `data:${image.media_type};base64,${image.content}`]))
    let changed = false
    for (const img of all("img[src]")) {
      const target = projectPath(entrypoint, img.getAttribute("src") ?? "")
      const picture = target ? pictures.get(target) : undefined
      if (picture) { img.setAttribute("src", picture); changed = true }
    }
    const page = changed ? `<!DOCTYPE html>\n${doc.documentElement.outerHTML}` : html
    for (const node of all("script,style,template,noscript,[hidden]")) node.remove()
    return (doc.documentElement.querySelector("body")?.textContent ?? "").replace(/\s+/g, "").length >= READABLE ? page : null
  } catch { return null }
}

/**
 * An App's own first page inside a card, scaled down. It is the static view:
 * the viewer's sandbox, which removes the author's code, and it takes no click
 * or focus.
 */
export function AppPage({ page, fallback }: { page: AppPagePreview; fallback: React.ReactNode }) {
  const html = useMemo(() => readablePage(page), [page])
  const screens = useMemo(() => [page.entrypoint], [page.entrypoint])
  if (!html) return fallback
  // Laid out at four times the card's width and scaled back, so the page keeps its desktop look.
  return <>{fallback}<div inert data-app-preview="" className="pointer-events-none absolute left-0 top-0 h-[400%] w-[400%] origin-top-left scale-25">
    <ArtifactPreviewFrame title="" html={html} files={page.files} path={page.entrypoint} screens={screens} selectMode={false} onSelect={nothing} onNavigate={nothing} />
  </div></>
}
