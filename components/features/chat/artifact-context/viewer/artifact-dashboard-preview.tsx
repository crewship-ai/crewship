"use client"
import { useEffect, useMemo, useRef, useState } from "react"
import { useSessionSafe } from "@/hooks/use-auth"
import { cn } from "@/lib/utils"
import { artifactProjectDocument, artifactProjectQuote } from "@/lib/pages/artifact-project-preview"
import { DASHBOARD_DATA_MESSAGE, type DashboardCollection, type DashboardManifest } from "@/lib/pages/artifact-dashboard"
import type { ArtifactFile } from "../projects/types"
import { DASHBOARD_PREVIEW_LIMIT_ERROR, useArtifactDashboardData } from "../projects/use-artifact-dashboard-data"
import { isValidAnchorSelector } from "./element-select"
import { useVersionFiles, type VersionFilesSource } from "./use-version-files"
import { useKeptVersion } from "./use-kept-version"
import type { PreviewSelection } from "./artifact-preview-frame"

interface Props {
  workspaceId: string; pageId: string; codeVersion: number; files: ArtifactFile[]; path: string; title: string
  selectMode: boolean; onSelect: (selection: PreviewSelection) => void; onNavigate: (path: string) => void; versionFiles?: VersionFilesSource; className?: string
  /** The version still on screen in place of `codeVersion`, which is not drawn yet. Null once it is. */
  onKept?: (version: number | null) => void
}
type Shown = Props & { manifest: DashboardManifest; collections: DashboardCollection[] }
/**
 * Data stays under the human's Page authority; this iframe has neither credentials nor author JavaScript.
 * Another version loads under the one on screen and takes its place once it is drawn with its data. An error,
 * a refusal or another reader ends both.
 */
export function ArtifactDashboardPreview(props: Props) {
  const data = useArtifactDashboardData(props)
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const place = JSON.stringify([user, props.workspaceId, props.pageId, props.path, props.selectMode])
  const [drawn, setDrawn] = useState<{ place: string; scope: string; shown: Shown } | null>(null)
  const readable = Boolean(data.manifest && data.enabled && !data.error && !data.limitExceeded)
  if (drawn && (!readable || drawn.place !== place)) setDrawn(null)
  const before = readable && drawn?.place === place && drawn.scope !== data.scope ? drawn : null
  useKeptVersion(before?.shown.codeVersion ?? null, props.onKept)
  if (data.limitExceeded) return <p role="alert" className="p-4 text-sm">{DASHBOARD_PREVIEW_LIMIT_ERROR}</p>
  if (!data.manifest || !data.enabled) return <p role="status" className="p-4 text-sm">This app’s data preview is unavailable.</p>
  if (data.error || !data.collections && !before) return <p role={data.error ? "alert" : "status"} className="p-4 text-sm">{data.error ? "The app’s data is unavailable. Reload to check access." : "Loading the app’s data…"}</p>
  const now = data.collections ? { scope: data.scope, shown: { ...props, manifest: data.manifest, collections: data.collections } } : null
  // Newer rows of the version on screen are its rows, also while the next one loads.
  if (now && drawn?.scope === now.scope && drawn.shown.collections !== now.shown.collections) setDrawn({ ...drawn, shown: now.shown })
  // The old frame stays first: a frame that moves in the document loads again.
  return <div className={cn("relative size-full", props.className)}>
    {[...before ? [before] : [], ...now ? [now] : []].map(({ scope, shown }) => <DashboardFrame key={`${scope}:${props.path}:${props.selectMode}`} {...shown}
      outgoing={scope === before?.scope} waiting={Boolean(before) && scope !== before?.scope} onDrawn={() => setDrawn({ place, scope, shown })} />)}
  </div>
}

function DashboardFrame({ files, path, codeVersion, selectMode, title, onSelect, onNavigate, versionFiles, manifest, collections, outgoing, waiting, onDrawn }: Shown & {
  /** The next version is loading over this one: still seen, but nothing more is chosen in it. */
  outgoing: boolean
  /** The version before is in view meanwhile. */
  waiting: boolean
  onDrawn: () => void
}) {
  const frame = useRef<HTMLIFrameElement>(null)
  const attached = useVersionFiles(frame, versionFiles, selectMode)
  const token = useMemo(() => Array.from(crypto.getRandomValues(new Uint8Array(32)), value => value.toString(16).padStart(2, "0")).join(""), [])
  const source = useMemo(() => artifactProjectDocument(files, path, token, selectMode, { hostOrigin: window.location.origin, codeVersion, collections: manifest.collections }, attached.files), [files, path, token, selectMode, codeVersion, manifest.collections, attached.files])
  const latest = useRef({ collections, onSelect, onNavigate, selectMode, files, outgoing, onDrawn })
  latest.current = { collections, onSelect, onNavigate, selectMode, files, outgoing, onDrawn }
  const sequence = useRef(0)
  const post = () => frame.current?.contentWindow?.postMessage({ type: DASHBOARD_DATA_MESSAGE, token, code_version: codeVersion, seq: ++sequence.current, collections: latest.current.collections }, "*")
  useEffect(post, [collections, token, codeVersion])
  useEffect(() => {
    const receive = (event: MessageEvent) => {
      const data = event.data, current = latest.current
      if (event.origin !== "null" || event.source !== frame.current?.contentWindow || !data || data.token !== token || current.outgoing) return
      if (typeof data.screen === "string" && current.files.some(file => file.path === data.screen && file.media_type === "text/html")) current.onNavigate(data.screen)
      else if (current.selectMode && typeof data.selector === "string" && isValidAnchorSelector(data.selector) && typeof data.quote === "string" && data.quote.length <= 5000) current.onSelect({ selector: data.selector, quote: artifactProjectQuote(data.quote) })
    }
    window.addEventListener("message", receive)
    return () => window.removeEventListener("message", receive)
  }, [token])
  const painted = useRef(0)
  useEffect(() => () => cancelAnimationFrame(painted.current), [])
  // The values go in just after the load, so it is seen from the next painted frame.
  const load = () => {
    post()
    cancelAnimationFrame(painted.current)
    painted.current = requestAnimationFrame(() => { painted.current = requestAnimationFrame(() => latest.current.onDrawn()) })
  }
  return <><iframe ref={node => { frame.current = node; node?.setAttribute("credentialless", "") }} title={title} sandbox="allow-scripts" referrerPolicy="no-referrer" srcDoc={source} onLoad={load} inert={outgoing || waiting}
    className={cn("block size-full border-0 bg-white", outgoing && "absolute inset-0")} style={{ opacity: waiting ? 0 : 1 }} />{attached.viewer}</>
}
