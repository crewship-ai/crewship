"use client"

import * as React from "react"
import Link from "next/link"
import { FileClock } from "lucide-react"
import { EmptyState } from "@/components/layout/empty-state"
import { Button } from "@/components/ui/button"
import { useIsInstanceAdmin } from "@/hooks/use-auth"
import { nativeAppLabel } from "@/lib/mooring/native-app-off"

/** Why this server cannot open a document's editor now (`editor_state` of the availability answer). */
export type CraftEditorWaitState = "preparing" | "failed" | "off"

export function craftEditorWaitState(fields: Record<string, unknown>): CraftEditorWaitState | undefined {
  const state = fields.editor_state
  return state === "preparing" || state === "failed" || state === "off" ? state : undefined
}

/** How long until the next question: soon at first, then ever less often. Someone has to act on the other two. */
export const WAIT_FIRST_MS = 5_000
export const WAIT_LONGEST_MS = 30_000
export const WAIT_ACTED_ON_MS = 60_000

const waitTitle = (state: CraftEditorWaitState, label: string) =>
  state === "preparing" ? `${label} is getting ready` : state === "off" ? `${label} is turned off on this server` : `${label} isn’t ready on this server`
const AdminArtifacts = ({ className }: { className?: string }) => <Link href="/admin?tab=artifacts" target="_blank" className={className}>Open Admin, Artifacts</Link>

/** The same in one line above a document that stays in view meanwhile. It asks nothing itself: the editor below does. */
export function CraftEditorWaitLine({ state, application }: { state: CraftEditorWaitState; application?: string }) {
  const admin = useIsInstanceAdmin() === true
  const label = nativeAppLabel(application) ?? "The editor"
  return <p role="status" data-testid="craft-editor-wait-line" className="text-xs leading-5 text-muted-foreground">
    {waitTitle(state, label)}. You can keep reading; the editor opens here by itself{state === "preparing" ? "." : admin ? " once that is fixed. " : " once an administrator fixes that."}
    {admin && state !== "preparing" && <AdminArtifacts className="underline underline-offset-2" />}
  </p>
}

/**
 * Shown in place of an editor this server cannot open yet. It asks again through `onAsk` and the caller opens the
 * document once the answer says so. `answered` counts the finished questions, failed ones too: the next one is only
 * planned after the last has ended. A page in the background asks nothing; it asks at once when it is back.
 */
export function CraftEditorWait({ state, application, answered, onAsk }: {
  state: CraftEditorWaitState; application?: string; answered: number; onAsk: () => void
}) {
  const admin = useIsInstanceAdmin() === true
  const ask = React.useRef(onAsk)
  React.useEffect(() => { ask.current = onAsk })
  const delay = React.useRef(WAIT_FIRST_MS)
  React.useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined
    const plan = () => {
      clearTimeout(timer)
      timer = document.hidden ? undefined : setTimeout(() => {
        delay.current = Math.min(delay.current * 1.5, WAIT_LONGEST_MS)
        ask.current()
      }, state === "preparing" ? delay.current : WAIT_ACTED_ON_MS)
    }
    const visible = () => {
      clearTimeout(timer)
      if (document.hidden) return
      delay.current = WAIT_FIRST_MS
      ask.current()
    }
    plan()
    document.addEventListener("visibilitychange", visible)
    window.addEventListener("online", visible)
    return () => { clearTimeout(timer); document.removeEventListener("visibilitychange", visible); window.removeEventListener("online", visible) }
  }, [answered, state])

  const label = nativeAppLabel(application) ?? "The editor", it = nativeAppLabel(application) ?? "the editor"
  const title = waitTitle(state, label)
  // Word also waits here for the earlier version a document was written with, while Word itself runs.
  const failed = application === "wordcraft"
    ? "Your document is safe. It needs a version of Word that isn’t on this server. An administrator can add it. After that, the document opens here by itself."
    : `Your document is safe. An administrator needs to finish installing ${it}. After that, the document opens here by itself.`
  const member = {
    preparing: `The server is preparing ${it} after an update. Your document is safe and opens here by itself. If you leave, try again in a few minutes.`,
    failed,
    off: `Your document is safe. Ask an administrator to turn ${it} on. After that, the document opens here by itself.`,
  }[state]
  const file = application ? `crewship-craft-${application}.craftpkg` : "the .craftpkg file"
  const administrator = {
    preparing: member,
    failed: `Your document is safe. Open Admin, Artifacts, where the ${label} card says why. Install ${it} again there. If this server has no internet access, choose “Install ${it} from file” and use ${file} from this Crewship release.`
      + (application === "wordcraft" ? " If the card says Word is ready, this document needs an earlier Word version. The server log says why it could not be added." : ""),
    off: `The document is safe. Turn ${it} on in Admin, Artifacts. After that, it opens here by itself.`,
  }[state]
  return <section role="status" data-craft-editor-wait={state} className="grid min-h-72 flex-1 place-items-center p-4">
    <EmptyState size="compact" icon={FileClock} title={title} description={admin ? administrator : member}
      action={admin && state !== "preparing"
        ? <Button asChild size="sm" variant="outline" className="coarse:min-h-[44px]"><AdminArtifacts /></Button>
        : undefined} />
  </section>
}
