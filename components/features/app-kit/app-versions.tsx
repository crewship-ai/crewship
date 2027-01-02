"use client"

import { useLayoutEffect, useRef, useState, useSyncExternalStore } from "react"
import { AgentActivityLine } from "@/components/features/pages/agent-activity-line"
import { appChange } from "@/components/features/chat/artifact-context/projects/app-activity"
import { useSessionSafe } from "@/hooks/use-auth"
import { memberPlace, onDrafts, typedIn } from "@/lib/pages/app-kit/form"
import type { AppKitViewProps } from "./app-kit-view"
import { NewVersion } from "./new-version"

interface Props extends AppKitViewProps {
  /** AppKitView, loaded by the page around it. */
  view: React.ComponentType<AppKitViewProps>
  /** The version given is the newest one, not one picked from the history. */
  latest: boolean
  /** Who saved which version, where this person may know it. */
  versions?: readonly { version: number; actor?: string }[]
  /** The version kept on screen while a newer one waits, and null once none does. */
  onKept?: (version: number | null) => void
  /** What is said below the App. Without it the line is there only for an offer. */
  line?: { now?: string; otherwise: string }
}

/**
 * An App that follows its newest version. While a form has something typed in
 * it, the next version waits: it opens when the answers are saved or taken
 * back, or when the person asks for it.
 */
export function AppVersions({ view: View, latest, versions, onKept, line, ...next }: Props) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const place = memberPlace(user, next.source.workspaceId, next.pageId)
  const { version } = next.source
  const mayWrite = next.access !== undefined && next.access.forms !== "closed"
  const drawn = useRef<{ place: string; latest: boolean; props: AppKitViewProps } | null>(null)
  // This person changed the App from inside it, so the next version is theirs.
  const own = useRef(false)
  // What was said or asked holds for this person, with these rights, in this App and place in its history.
  const right = JSON.stringify([place, mayWrite, latest, Boolean(versions?.length)])
  const [asked, setAsked] = useState<{ right: string; version: number } | null>(null)
  const [screen, setScreen] = useState<string | null>(null)
  const [note, setNote] = useState<{ version: number; right: string; text: string } | null>(null)
  if (asked && asked.right !== right) setAsked(null)
  if (note && note.right !== right) setNote(null)
  useLayoutEffect(() => () => { own.current = false }, [right])
  const before = drawn.current?.place === place && drawn.current.latest && latest && drawn.current.props.source.version < version ? drawn.current.props : null
  const last = drawn.current?.props.check.app
  const typed = useSyncExternalStore(onDrafts, () => Boolean(last && typedIn(place, last)), () => false)
  const mine = own.current || versions?.find(item => item.version === version)?.actor === user
  const waits = before !== null && typed && mayWrite && !mine && !(asked?.right === right && asked.version === version)
  const kept = waits ? before.source.version : null
  const tell = useRef(onKept)
  tell.current = onKept
  useLayoutEffect(() => {
    if (kept === null) return
    tell.current?.(kept)
    return () => tell.current?.(null)
  }, [kept])
  if (!waits && screen !== null) setScreen(null)

  const { files } = next
  useLayoutEffect(() => {
    if (waits || !before) return
    own.current = false
    const between = versions?.filter(item => item.version > before.source.version && item.version <= version) ?? []
    // Whoever may not see the history is not told who it was.
    const agent = between.length === version - before.source.version && between.every(item => item.actor?.startsWith("agent:"))
    const text = mayWrite && versions && appChange(before.files, files, agent)
    setNote(text ? { version, right, text } : null)
  }, [waits, before, version, files, mayWrite, versions, right])
  useLayoutEffect(() => { if (!waits) drawn.current = { place, latest, props: next } })

  const shown: AppKitViewProps = waits ? {
    ...before, access: { forms: "open", remove: false }, screen: screen ?? before.screen, onScreen: id => { setScreen(id); next.onScreen(id) },
    sharing: next.sharing && { version: next.sharing.version }, next: { version, app: next.check.app, files: next.source.files },
  } : { ...next, onChanged: next.onChanged && (() => { own.current = true; next.onChanged?.() }) }
  const said = note?.version === version && note.right === right ? note.text : undefined
  return <div className="flex h-full min-h-0 flex-col">
    <div className="relative min-h-0 flex-1"><View {...shown} /></div>
    {waits ? <NewVersion onShow={() => setAsked({ right, version })} /> : line && <div className="h-7 shrink-0 border-t px-3 py-1">
      <AgentActivityLine text={line.now ?? said ?? line.otherwise} saved={!line.now && Boolean(said)} />
    </div>}
  </div>
}
