"use client"

import { useRef, useState, type MouseEvent, type ReactNode } from "react"
import { picturePath } from "@/lib/pages/app-kit/check"
import { isVersionImage } from "@/lib/pages/version-files"
import { useAppKit, type PhotoCopy } from "./context"
import { useOnDemand } from "./on-demand"

const loadViewer = () => import("./picture-viewer").then(({ PictureViewer }) => PictureViewer)

/** `key` stays with a picture while live data adds or removes others. */
export interface Picture {
  key: string
  /** A picture attached to the version, or in its place `photo`, one kept beside a row. */
  path?: unknown
  photo?: PhotoCopy
  alt: string; caption?: string | null
  /** For who may take the picture away for good. */
  remove?: { act: () => Promise<"saved" | "changed" | "denied" | "unknown"> }
}

/**
 * Shows the pictures of one block over the whole screen. `zoom(key)` is for
 * the button of a picture; `viewer` is rendered once in the block.
 */
export function useZoom(pictures: readonly Picture[]): { zoom: (key: string) => (event: MouseEvent<HTMLElement>) => void; viewer: ReactNode } {
  const { files, words } = useAppKit()
  const { code: Viewer, failed, start } = useOnDemand(loadViewer)
  const [open, setOpen] = useState<string>()
  const opener = useRef<HTMLElement | null>(null)
  // The same ones that have a button: described, and a picture of this version.
  const shown = pictures.filter(({ path, photo, alt }) => {
    if (photo) return true
    const file = alt && picturePath(path) ? files.get(path) : undefined
    return file && isVersionImage(file)
  })
  const at = shown.findIndex(picture => picture.key === open)
  return {
    zoom: key => event => { opener.current = event.currentTarget; setOpen(key); start() },
    viewer: failed ? <p role="alert" className="app-problem">{words.notOpened}</p> : at >= 0 && Viewer && <Viewer picture={shown[at]} at={at} count={shown.length} onMove={step => setOpen(shown[at + step]?.key ?? shown[at].key)}
      onClose={() => setOpen(undefined)} onClosed={() => opener.current?.focus()} />,
  }
}
