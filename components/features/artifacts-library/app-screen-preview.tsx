"use client"

import { useId, useMemo, type ReactNode } from "react"
import { AppFrame } from "@/components/features/app-kit/app-frame"
import { FileRefused, type AppSource } from "@/components/features/app-kit/context"
import type { AppPagePreview } from "@/hooks/use-content-preview"
import { checkApp } from "@/lib/pages/app-kit/check"
import { withoutForms } from "@/lib/pages/app-kit/visible"

const nothing = () => {}
const bytesOf = (base64: string) => Uint8Array.from(atob(base64), char => char.charCodeAt(0)).buffer

/**
 * The first screen of an App made of blocks, scaled down inside a card. It is
 * drawn from the server's answer alone: it reads and changes nothing, and what
 * the answer leaves out, such as a 3D model, shows its picture.
 */
export default function AppScreenPreview({ page, fallback }: { page: AppPagePreview; fallback: ReactNode }) {
  const place = `card:${useId()}`
  const app = useMemo(() => checkApp(page.files).app, [page.files])
  const source = useMemo((): AppSource => {
    // The path is as good as a digest here: nothing else is ever asked for.
    const files = page.images.map(({ path, media_type }) => ({ path, media_type, sha256: path, size: 0, inline: true }))
    const refuse = async () => { throw new FileRefused() }
    return {
      place, version: 1, edition: "1", files, data: { state: "ready", collections: new Map((page.data ?? []).map(feed => [feed.collection, feed])) },
      readFile: async file => { const image = page.images.find(item => item.path === file.path); return image ? bytesOf(image.content) : refuse() },
      readPhoto: refuse, readDrawing: async () => null, openDrawing: nothing, openFile: nothing, viewer: null, actions: null, proposals: null, answers: null,
    }
  }, [page, place])
  // A screen with only forms is not shown to those who only look.
  if (!app || withoutForms(app.screens.slice(0, 1)).length === 0) return fallback
  // Laid out at four times the card's width and scaled back, so the App keeps its desktop look.
  return <div inert data-app-preview="" className="pointer-events-none absolute left-0 top-0 h-[400%] w-[400%] origin-top-left scale-25">
    <AppFrame app={app} source={source} screen={app.screens[0].id} onScreen={nothing} />
  </div>
}
