"use client"

import { useEffect, useRef, useState, type MouseEvent, type RefObject } from "react"
import { useQuery } from "@tanstack/react-query"
import { picturePath } from "@/lib/pages/app-kit/check"
import { isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import { FileRefused, scrollerOf, useAppKit, type PhotoCopy } from "./context"

/** The bytes of one file of the version on screen, once `wanted`. */
export function useFileBytes(file: VersionFile | undefined, wanted: boolean): { bytes: ArrayBuffer | undefined; error: unknown } {
  const { source } = useAppKit()
  const { data: bytes, error } = useQuery({
    queryKey: ["app-kit-file", source.place, source.version, file?.sha256],
    enabled: wanted && Boolean(file),
    queryFn: ({ signal }) => source.readFile(file!, signal),
    // Kept only while it is drawn, so nothing outlives the reader's access.
    retry: (failures, error) => failures < 1 && !(error instanceof FileRefused), gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false,
  })
  return { bytes, error }
}

interface Shown { url: string | undefined; failed: boolean; onError: () => void }

/** An address in this page for bytes the server sent, as long as they are drawn. */
function useShown(bytes: ArrayBuffer | undefined, type: string | undefined, failed: boolean): Shown {
  const [url, setUrl] = useState<string>()
  const [broken, setBroken] = useState(false)
  useEffect(() => {
    if (!bytes) return
    const next = URL.createObjectURL(new Blob([bytes], { type }))
    setUrl(next); setBroken(false)
    return () => { setUrl(undefined); URL.revokeObjectURL(next) }
  }, [bytes, type])
  return { url, failed: failed || broken, onError: () => setBroken(true) }
}

/** True from the moment the element comes near the screen. */
export function useNear(frame: RefObject<HTMLElement | null>): boolean {
  const [near, setNear] = useState(typeof IntersectionObserver === "undefined")
  useEffect(() => {
    if (!frame.current || typeof IntersectionObserver === "undefined") return
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) { setNear(true); observer.disconnect() } }, { root: scrollerOf(frame.current), rootMargin: "600px" })
    observer.observe(frame.current)
    return () => observer.disconnect()
  }, [frame])
  return near
}

/** A photo the server keeps beside a row, once `wanted`. */
export function usePhoto(photo: PhotoCopy | undefined, wanted: boolean): Shown {
  const { source } = useAppKit()
  const { data: bytes, error } = useQuery({
    queryKey: ["app-kit-photo", source.place, source.version, photo?.collection, photo?.document, photo?.proposal, photo?.copy.sha256],
    enabled: wanted && Boolean(photo),
    queryFn: ({ signal }) => source.readPhoto(photo!, signal),
    retry: (failures, error) => failures < 1 && !(error instanceof FileRefused), gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false,
  })
  return useShown(bytes, photo?.type, Boolean(error))
}

/**
 * A picture attached to the version on screen, once `wanted`. The
 * path may come from live data, so it passes the same check as one written in
 * app.json and is only looked up in this version's list; the server decides
 * what type the file is.
 */
export function usePicture(path: unknown, wanted: boolean): Shown {
  const { files } = useAppKit()
  const found = picturePath(path) ? files.get(path) : undefined
  const file = found && isVersionImage(found) ? found : undefined
  const { bytes, error } = useFileBytes(file, wanted)
  return useShown(bytes, file?.media_type, !file || Boolean(error))
}

/**
 * An attached picture in its place in the App, read when it comes near the
 * screen. With `onZoom` it is a button, unless the picture says nothing.
 */
export function AttachedImage({ path, alt, logo, onZoom }: { path: unknown; alt: string; logo?: boolean; onZoom?: (event: MouseEvent<HTMLElement>) => void }) {
  const { words } = useAppKit()
  const frame = useRef<HTMLSpanElement>(null)
  const { url, failed, onError } = usePicture(path, useNear(frame))
  const picture = url && <img src={url} alt={alt} onError={onError} />
  return <span ref={frame} className={logo ? "app-logo" : "app-image"} data-state={failed ? "missing" : url ? "ready" : "loading"}>
    {failed
      ? <span className="app-image-missing">{alt ? words.noPictureOf(alt) : <span aria-hidden="true">{words.noPicture}</span>}</span>
      : picture && alt && onZoom ? <button type="button" className="app-zoomable" aria-haspopup="dialog" aria-label={words.enlarge(alt)} onClick={onZoom}>{picture}</button> : picture}
  </span>
}
