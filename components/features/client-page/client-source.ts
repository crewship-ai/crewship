"use client"

import { useMemo } from "react"
import type { AppAnswers, AppData, AppSource } from "@/components/features/app-kit/context"
import type { AppLanguage } from "@/lib/pages/app-kit/language"
import { parseDrawing, type DrawingPreview } from "@/lib/pages/drawing-preview"
import type { VersionFile } from "@/lib/pages/version-files"
import type { ClientAppInfo } from "./api"
import { useClientFiles } from "./client-files"
import { addressesIn } from "./collections"

/** The PDF of a drawing, as a file of its own. */
const pdfOf = (path: string, sha256: string): VersionFile => ({ path: path.replace(/\.[^./]*$/, "") + ".pdf", sha256, size: 0, media_type: "application/pdf", inline: true })

/**
 * The App as a client gets it, on their page and in the owner's preview: only
 * what the answers of the server hold, read from the addresses they give.
 * `photos` are the addresses of photos by digest, `assets` is where the parts
 * of PDF.js are. `read` gets no address for what the answers do not hold.
 */
export function useClientSource({ place, lang, info, data, photos, read, assets, answers }: {
  place: string; lang: AppLanguage; info: ClientAppInfo; data: AppData; photos: ReadonlyMap<string, string>
  read: (url: string | undefined, signal: AbortSignal) => Promise<ArrayBuffer>; assets: string; answers: AppAnswers
}): AppSource {
  const address = useMemo(() => addressesIn([...info.attachments, ...info.drawings ?? []]), [info])
  const drawings = useMemo(() => new Map<string, DrawingPreview | null>(info.drawings?.map(({ path, sha256, ...rest }) => [path, parseDrawing({ ...rest, state: "ready", pdf: { sha256 } })])), [info])
  const readFile = (file: VersionFile, signal: AbortSignal) => read(address.get(file.sha256), signal)
  const { open, viewer } = useClientFiles(readFile, lang, assets)
  return {
    place, version: info.version, edition: `${info.version}.${info.release}`, files: info.attachments, data, readFile,
    readPhoto: ({ copy }, signal) => read(photos.get(copy.sha256), signal),
    // Made and approved before a client opens the page, so nothing is ever waited for.
    readDrawing: async path => drawings.get(path) ?? null,
    openDrawing: (path, title, pdf) => open(pdfOf(path, pdf), title), openFile: open, viewer,
    actions: null, proposals: null, answers,
  }
}
