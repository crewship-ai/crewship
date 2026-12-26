"use client"

import { useEffect, useMemo, useRef } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { addEntryPhoto, ArtifactRequestError, decideProposal, entryPhotoUrl, fetchArtifactBytes, fetchArtifactDrawing, fetchArtifactFile, proposalPhotoUrl, removeEntryPhoto, showEntryPhotos, showEntrySet, uploadArtifactFile } from "@/components/features/chat/artifact-context/projects/client"
import type { ArtifactFile } from "@/components/features/chat/artifact-context/projects/types"
import { useArtifactDashboardData } from "@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data"
import { useArtifactProposals } from "@/components/features/chat/artifact-context/projects/use-artifact-proposals"
import { fileRefused, useFileViewer, type VersionFilesSource } from "@/components/features/chat/artifact-context/viewer/use-version-files"
import { useSessionSafe } from "@/hooks/use-auth"
import type { App } from "@/lib/pages/app-kit/check"
import { memberPlace } from "@/lib/pages/app-kit/form"
import { WORDS } from "@/lib/pages/app-kit/language"
import { removeEntry, sendForm, setTask, type MemberPlace } from "@/lib/pages/app-kit/member-requests"
import { PhotoQueue, photoSent } from "@/lib/pages/app-kit/photo-queue"
import { bodyOf, shrinkPhoto } from "@/lib/pages/app-kit/shrink-photo"
import { FileRefused, type AppActions, type AppData, type AppSource, type Replaced } from "./context"
import { UnsentPhotos } from "./unsent-photos"

const NO_DASHBOARD: ArtifactFile[] = []
const NO_FILES: AppSource["files"] = []

async function upload(workspaceId: string, slug: string, change: Parameters<typeof uploadArtifactFile>[2], file: File, signal: AbortSignal): Promise<Replaced> {
  const { status, code, ...saved } = await uploadArtifactFile(workspaceId, slug, change, await bodyOf(file), signal)
  if (saved.version) return { ...saved, version: saved.version }
  if (code === "app_blocks_full") return { failed: "full" }
  if (code === "photo_busy") return { failed: "busy" }
  if (code.startsWith("photo_")) {
    const sent = photoSent(status, code)
    return { failed: "photo", why: typeof sent === "object" && "refused" in sent ? sent.refused : "other" }
  }
  if (status === 409) return { failed: "changed" }
  if (status === 413 || status === 507) return { failed: "large" }
  if ([401, 403, 404].includes(status)) return { failed: "denied" }
  return { failed: status === 422 || status === 400 && code !== "upload_incomplete" ? "content" : "unknown" }
}

/** 404: the row or its photo is gone, which the new rows show. */
const decided = (status: number): "changed" | "denied" | "unknown" => status === 409 || status === 404 ? "changed" : status === 401 || status === 403 ? "denied" : "unknown"

/** `takes` is the version that takes a change made in the block with this ID. */
export const memberActions = (place: MemberPlace, slug: string, refresh: AppActions["refresh"], photos: PhotoQueue, takes: (block: string) => number = () => place.version): AppActions => ({
  send: (block, draft, lang) => sendForm({ ...place, version: takes(block.id) }, block, draft, lang),
  removeEntry: (collection, entry) => removeEntry(place, collection, entry),
  setTask: (block, task, done) => setTask({ ...place, version: takes(block) }, block, task, done),
  replaceFile: (path, message, file, signal) => upload(place.workspaceId, slug, { base_version: place.version, path, message }, file, signal),
  addFile: ({ version, show }, message, file, signal) => upload(place.workspaceId, slug, { base_version: version, path: file.name || "file", message, show }, file, signal),
  showEntry: (collection, { id, version }, shown) => showEntryPhotos(place.workspaceId, slug, collection, id, { version, shown }).then(() => "saved" as const, error => decided(error instanceof ArtifactRequestError ? error.status : 0)),
  showSet: (collection, digest, shown) => showEntrySet(place.workspaceId, slug, collection, { digest, shown }).then(() => "saved" as const, error => decided(error instanceof ArtifactRequestError ? error.status : 0)),
  decide: (proposal, decision) => decideProposal(place.workspaceId, slug, proposal, decision).then(() => "saved" as const, error => decided(error instanceof ArtifactRequestError ? error.status : 0)),
  photos,
  removePhoto: (collection, { id, version }, sha256) => removeEntryPhoto(place.workspaceId, slug, collection, id, sha256, version).then(status => status >= 200 && status < 300 ? "saved" as const : decided(status)),
  refresh,
})

/** A newer version than the one on screen, which waits for what the person is typing. */
export interface NextVersion { version: number; app: App | null; files?: AppSource["files"] }

/** The block with this ID, as JSON; the same one in two versions means the same to the server. */
function blockIn(app: App | null | undefined, id: string): string | undefined {
  const open: unknown[] = app ? [app.screens] : []
  while (open.length) {
    const value = open.pop()
    if (value === null || typeof value !== "object") continue
    if ("type" in value && "id" in value && value.id === id) return JSON.stringify(value)
    open.push(...Object.values(value))
  }
}

/** The App read and changed with the session of the signed-in member. */
export function useMemberSource(source: VersionFilesSource, pageId: string, files: ArtifactFile[], app: App, guest = false, next?: NextVersion): AppSource {
  const { workspaceId, slug, version, onRefused } = source, { lang } = app
  // Rows and photos belong to the App, not to one version, and an editor may read only the newest.
  const live = next?.version ?? version
  const read = useArtifactDashboardData({ workspaceId, pageId, codeVersion: live, files: guest ? NO_DASHBOARD : files })
  const { pending } = read
  // The rows stay on screen while the same ones are read for another version.
  const rows = useRef<{ of: string; collections: NonNullable<typeof read.collections> } | null>(null)
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const of = JSON.stringify([user, workspaceId, pageId, read.manifest?.collections])
  const collections = read.collections ?? (pending && rows.current?.of === of ? rows.current.collections : undefined)
  useEffect(() => { rows.current = collections ? { of, collections } : null }, [of, collections])
  const proposals = useArtifactProposals({ workspaceId, pageId, codeVersion: live, enabled: Boolean(collections?.length) })
  const client = useQueryClient()
  const viewer = useFileViewer(source, { lang, words: WORDS[lang].file })
  const data = useMemo<AppData>(() => collections ? { state: "ready", collections: new Map(collections.map(item => [item.collection, item])) } : { state: pending ? "loading" : "unavailable" }, [collections, pending])
  const refresh = () => client.invalidateQueries({ queryKey: ["artifact-dashboard-data"] }).catch(() => {})
  const place = memberPlace(user, workspaceId, pageId)
  const photos = useMemo(() => new PhotoQueue(shrinkPhoto), [place]) // eslint-disable-line react-hooks/exhaustive-deps -- photos chosen for one App never go to another
  useEffect(() => () => photos.stop(), [photos])
  // Photos go to the newest version seen: looking at an older one does not send them there.
  const newest = useRef({ place, version: live })
  useEffect(() => {
    if (newest.current.place !== place || live > newest.current.version) newest.current = { place, version: live }
    photos.port = {
      send: async ({ collection, id }, body, name, signal) => {
        const { status, code, after } = await addEntryPhoto(workspaceId, slug, newest.current.version, collection, id, body, name, signal)
        return photoSent(status, code, after)
      },
      saved: () => void refresh(),
    }
  })
  /** Only a refusal says that the reader lost access. */
  const orRefused = (error: unknown): never => {
    if (!fileRefused(error)) throw error
    onRefused?.()
    throw new FileRefused()
  }
  const attached = (path: string) => source.files?.find(file => file.path === path)
  return {
    place, version, edition: String(version), files: source.files ?? NO_FILES, data, proposals,
    readFile: (file, signal) => fetchArtifactFile(workspaceId, slug, next?.files?.some(item => item.sha256 === file.sha256) ? next.version : version, file.sha256, signal).catch(orRefused),
    readPhoto: ({ collection, document, copy, proposal }, signal) => fetchArtifactBytes(proposal ? proposalPhotoUrl(workspaceId, slug, live, proposal, copy.sha256) : entryPhotoUrl(workspaceId, slug, live, collection, document, copy.sha256), signal).catch(error => {
      if (!(error instanceof ArtifactRequestError) || error.status !== 404) return orRefused(error)
      void refresh()
      throw new FileRefused()
    }),
    readDrawing: async (path, signal) => attached(path) ? fetchArtifactDrawing(workspaceId, slug, version, path, signal).catch(orRefused) : null,
    openDrawing: (path, title, pdf) => { const file = attached(path); if (file) viewer.open(file, undefined, title, pdf) },
    openFile: (file, title) => viewer.open(file, undefined, title), viewer: <>{viewer.viewer}<UnsentPhotos queue={photos} /></>,
    guest,
    actions: guest ? null : memberActions({ user, workspaceId, pageId, version }, slug, refresh, photos,
      block => { const here = next && blockIn(app, block); return here && here === blockIn(next.app, block) ? next.version : version }),
    answers: null,
  }
}
