"use client"
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch, AUTH_EVENT } from "@/lib/api-fetch"
import { NewVersion } from "@/components/features/app-kit/new-version"
import { cn } from "@/lib/utils"
import { createInteractiveDataAccess, interactiveArtifactSource, InteractiveFrameSession, interactiveRuntimeProblem } from "@/lib/pages/interactive-artifact"
import { browserStorage, createViewerPrefs, viewerPrefsKey } from "@/lib/pages/viewer-prefs"
import type { ArtifactFile, ArtifactInteractiveRuntime } from "../projects/types"

interface Props {
  workspaceId: string; pageId: string; codeVersion: number; files: ArtifactFile[]; path: string; title: string
  runtime: ArtifactInteractiveRuntime
  /** The viewer's Edit right on the shown version; the server still decides every write. */
  canWrite: boolean
  /** This is the newest version, not one picked from the history. */
  latest?: boolean
  /** The version still on screen in place of `codeVersion`: that one waits or is not drawn yet. Null once it is. */
  onKept?: (version: number | null) => void
  /** The current Dashboard may remember this reader’s filter on this device. */
  rememberViewerPrefs?: boolean
  className?: string
}

/**
 * The artifact's own scripts run in the Page runtime on a separate site with an
 * opaque sandbox. They hold no Crewship credential; the broker below is their
 * only way to data, and it uses this viewer's session for each request.
 */
export function ArtifactInteractivePreview(props: Props) {
  const user = useSessionSafe()?.data?.user
  const [retired, setRetired] = useState(false)
  useEffect(() => {
    const retire = () => setRetired(true)
    window.addEventListener(AUTH_EVENT, retire)
    return () => window.removeEventListener(AUTH_EVENT, retire)
  }, [])
  // The version last drawn. It stays in view while the next one of the same screen loads, and only then goes.
  const [drawn, setDrawn] = useState<{ scope: string; props: Props } | null>(null)
  // The frame with something typed in it, and the frame given up for the next version in spite of that.
  // Both end with that frame: the same version opened again is another one, with nothing typed in it.
  const [typed, setTyped] = useState<string | null>(null)
  const [givenUp, setGivenUp] = useState<string | null>(null)
  const [kept, setKept] = useState<number | null>(null)
  const tell = useRef(props.onKept)
  tell.current = props.onKept
  useLayoutEffect(() => {
    if (kept === null) return
    tell.current?.(kept)
    return () => tell.current?.(null)
  }, [kept])
  const invalid = interactiveRuntimeProblem(props.runtime)
  if (invalid) return <p role="alert" className="p-4 text-sm">{invalid}</p>
  if (!user?.id || retired) return <p role="status" className="p-4 text-sm">Sign in again to open this interactive artifact.</p>
  // Everything but the version: another reader, screen or right never shows what the one before had.
  const scope = JSON.stringify([user.id, props.workspaceId, props.pageId, props.path, props.canWrite, props.rememberViewerPrefs, props.runtime.runtime_url])
  // What was left is not loaded again on the way back.
  if (drawn && drawn.scope !== scope) setDrawn(null)
  const before = drawn?.scope === scope && drawn.props.codeVersion !== props.codeVersion ? drawn.props : null
  // What is typed lives only in that frame. The next version is not even loaded until it is saved or given up.
  const frameOf = (version: number) => JSON.stringify([scope, version])
  const waits = before !== null && Boolean(before.latest && props.latest) && before.codeVersion < props.codeVersion && typed === frameOf(before.codeVersion) && givenUp !== typed
  // On screen until the next one is drawn, also once nothing holds that one back any more.
  const inView = before?.codeVersion ?? null
  if (kept !== inView) setKept(inView)
  // The old frame stays first: a frame that moves in the document loads again.
  return <div className="flex size-full flex-col">
    <div className="relative min-h-0 flex-1">
      {[...before ? [before] : [], ...waits ? [] : [props]].map(shown => <InteractiveFrame key={frameOf(shown.codeVersion)} {...shown} viewerName={user.name ?? ""} userId={user.id} readVersion={waits ? props.codeVersion : shown.codeVersion}
        outgoing={!waits && shown === before} replaces={before !== null && shown !== before} onDrawn={() => setDrawn({ scope, props: shown })}
        onTyped={now => setTyped(was => now ? frameOf(shown.codeVersion) : was === frameOf(shown.codeVersion) ? null : was)}
        onGone={() => { const ended = (was: string | null) => was === frameOf(shown.codeVersion) ? null : was; setTyped(ended); setGivenUp(ended) }} />)}
    </div>
    {waits && <NewVersion note="Showing it clears what you typed." onShow={() => setGivenUp(typed)} />}
  </div>
}

function InteractiveFrame({ workspaceId, pageId, codeVersion, files, path, title, runtime, canWrite, rememberViewerPrefs, className, viewerName, userId, outgoing, replaces, readVersion, onDrawn, onTyped, onGone }: Props & { viewerName: string; userId: string
  /** The next version is loading over this one: still seen, but nothing more is entered in it. */
  outgoing: boolean
  /** An older version is in view meanwhile. */
  replaces: boolean
  readVersion: number
  onDrawn: () => void
  onTyped: (typed: boolean) => void
  onGone: () => void }) {
  const frame = useRef<HTMLIFrameElement>(null)
  const [ready, setReady] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const drawn = useRef(onDrawn)
  drawn.current = onDrawn
  const said = useRef(onTyped)
  said.current = onTyped
  const gone = useRef(onGone)
  gone.current = onGone
  const reads = useRef(readVersion)
  reads.current = readVersion
  const name = useRef(viewerName)
  name.current = viewerName
  const source = useMemo(() => {
    try { return interactiveArtifactSource(files, path) }
    catch (cause) { return cause instanceof Error ? cause.message : "This screen cannot run." }
  }, [files, path])
  // Created on the frame's first load only, so a StrictMode re-run cannot end a live session.
  const session = useRef<InteractiveFrameSession | null>(null)
  // Retire the broker during the commit that removes the old frame.
  useLayoutEffect(() => () => { session.current?.close(); session.current = null; gone.current() }, [])
  const load = () => {
    if (typeof source === "string") return
    if (!session.current) {
      const prefs = rememberViewerPrefs ? createViewerPrefs(browserStorage, viewerPrefsKey(userId, workspaceId, pageId)) : undefined
      const access = createInteractiveDataAccess({ fetcher: apiFetch, workspaceId, pageId, codeVersion, readVersion: () => reads.current, viewerName: () => name.current, prefs })
      session.current = new InteractiveFrameSession(source, access, { collections: runtime.collections, canWrite, onReady: () => { setReady(true); drawn.current() }, onTyped: typed => said.current(typed) })
    }
    if (!session.current.load(frame.current?.contentWindow)) setError("The artifact navigated away from its verified document and was stopped. Reload to retry.")
  }
  useEffect(() => {
    if (ready) return
    const timeout = setTimeout(() => setError("The artifact did not finish loading. Reload to retry."), 20_000)
    return () => clearTimeout(timeout)
  }, [ready])
  if (typeof source === "string" || error) return <p role="alert" className="relative size-full bg-background p-4 text-sm">{typeof source === "string" ? source : error}</p>
  return <div className={outgoing ? "absolute inset-0" : "relative size-full"} aria-busy={!ready} inert={outgoing || replaces && !ready}>
    {runtime.development_same_origin && <p role="note" className="absolute right-2 top-2 z-10 rounded border bg-background px-2 py-1 text-xs">Development runtime: browser process isolation is not guaranteed.</p>}
    {!ready && !replaces && <p role="status" className="absolute inset-0 flex items-center justify-center text-sm">Loading interactive artifact…</p>}
    <iframe ref={frame} title={title} sandbox="allow-scripts" referrerPolicy="no-referrer" src={runtime.runtime_url}
      className={cn("block size-full border-0 bg-white", className)} style={{ opacity: ready ? 1 : 0 }}
      onLoad={load} />
  </div>
}
