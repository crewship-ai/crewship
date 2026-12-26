"use client"

import { useEffect, useState, type ComponentType, type ReactNode } from "react"

/**
 * A component whose code is fetched apart from the library's own. `start`
 * fetches it ahead of time; once it is here it renders at once, like an
 * ordinary import. `waiting` stands in its place until then.
 */
export function later<P extends object>(load: () => Promise<ComponentType<P>>) {
  let Code: ComponentType<P> | undefined
  let pending: Promise<void> | undefined
  const start = () => pending ??= load().then(code => { Code = code }, error => { pending = undefined; throw error })

  function Later({ waiting = null, failed, onFailed, ...props }: P & {
    waiting?: ReactNode
    /** What to show when the code did not arrive (offline, or the server was updated since this page opened). */
    failed?: (retry: () => void) => ReactNode
    onFailed?: () => void
  }) {
    const [state, setState] = useState<"waiting" | "ready" | "failed">("waiting")
    useEffect(() => {
      if (Code) { setState("ready"); return } // it arrived after this was drawn
      let gone = false
      start().then(() => { if (!gone) setState("ready") }, () => { if (!gone) { setState("failed"); onFailed?.() } })
      return () => { gone = true }
    }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one fetch per mount
    if (Code) return <Code {...props as unknown as P} />
    if (state !== "failed") return waiting
    return failed?.(() => {
      setState("waiting")
      // An updated server no longer has this page's files: only a reload gets the new ones. It first has to
      // answer, or the browser's own error page would take the place of this one.
      start().then(() => setState("ready"), () => fetch(window.location.href, { cache: "no-store" })
        .then(answer => { if (answer.ok) window.location.reload(); else setState("failed") }, () => setState("failed")))
    }) ?? null
  }
  return Object.assign(Later, { start })
}

/** What the library opens but does not show on its first screen. */
export const LaterArtifactDetail = later(() => import("./artifact-detail").then(module => module.ArtifactDetail))
export const LaterNewArtifactDialog = later(() => import("./new-artifact-dialog").then(module => module.NewArtifactDialog))
export const LaterNewDocumentDialog = later(() => import("@/components/features/pages/new-document-dialog").then(module => module.NewDocumentDialog))
export const LaterShareDialog = later(() => import("./sharing/share-dialog").then(module => module.ShareDialog))
export const LaterFolderSettingsDialog = later(() => import("./sharing/folder-settings-dialog").then(module => module.FolderSettingsDialog))
const all = [LaterArtifactDetail, LaterNewArtifactDialog, LaterNewDocumentDialog, LaterShareDialog, LaterFolderSettingsDialog]

/** Fetches all of it now. A failure is silent here: opening tries again and says so. */
export const fetchLater = () => Promise.allSettled(all.map(part => part.start()))

/** Fetches it once the list is on screen and the browser is idle, so that opening an artifact does not wait. */
export function useFetchLater(listed: boolean, detail: boolean) {
  // An address of one artifact needs the detail as soon as possible.
  useEffect(() => { if (detail) LaterArtifactDetail.start().catch(() => {}) }, [detail])
  useEffect(() => {
    if (!listed || (navigator as { connection?: { saveData?: boolean } }).connection?.saveData) return
    let idle: number | undefined
    const timer = setTimeout(() => {
      if (typeof window.requestIdleCallback === "function") idle = window.requestIdleCallback(() => void fetchLater(), { timeout: 5000 })
      else void fetchLater()
    }, 2000)
    return () => { clearTimeout(timer); if (idle !== undefined) window.cancelIdleCallback(idle) }
  }, [listed])
}
