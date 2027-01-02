"use client"

import * as React from "react"
import { Bot, UserRound } from "lucide-react"
import { validNativeVersion } from "@/lib/mooring/native-draft"
import { CraftStatusActionButton, CraftStatusBar, type CraftStatusAction, type CraftStatusMenuItem, type CraftStatusTone } from "./craft-status-bar"

export interface NativeCraftLeaseView {
  /** `live` only when the holder is this person in another editor session: true while that editor is
   * connected, false once its connection closed. A closed connection may come back after a short drop; if
   * it does not, its lease lapses at `expires_at` and Edit takes it then. */
  holder: { actor_id: string; display_name: string; kind: "human" | "agent"; live?: boolean } | null
  can_edit?: boolean
  /** Only the Page owner shares a version; Edit alone never offers it. */
  can_share?: boolean
  can_stop_agent?: boolean
  mine: boolean
  generation: string | null
  can_write: boolean
  acquired_at: string | null
  /** When an unrenewed lease lapses (TTL 15 s, renewed only while its editor is connected). */
  expires_at?: string | null
  handoff_requested_by: Array<{ request_id: string; display_name: string; kind: "human" | "agent" }>
}
/** What Edit (take over editing) and Stop editing (hand back) do, in one sentence each. */
export const TAKE_OVER_HINT = "You start editing the workbook; the agent does not write to it meanwhile."
export const HAND_BACK_HINT = "You stop editing and the agent may change the file again."
/** Taking over a document nobody edits. The host shows it itself: the other lock controls do not repeat it. */
export interface LeaseEdit { label: string; hint: string; disabled: boolean; onEdit: () => void }
/** `menu`: the file's own actions (download, publish), which have no row of their own where the host places the lock. */
export type PlaceLease = (controls: React.ReactNode, edit: LeaseEdit | null, menu: CraftStatusMenuItem[]) => React.ReactNode
/** The one wording of the lock actions, wherever they render. */
export const LEASE_LABELS = {
  acquire: "Edit",
  release: "Stop editing",
  request: "Ask to take over",
  requestOtherTab: "Ask the other tab to hand over",
  requested: "Request sent",
  handoff: (name: string) => `Hand over to ${name}`,
  stopAgent: (name: string) => `Stop ${name}`,
} as const
/** The person's own earlier editor session lost its connection; its lease lapses within seconds. */
export const OPENING_TO_EDIT = "Opening the editor…"
export const EARLIER_SESSION_ENDING = "Your earlier session ends in a moment"
export type NativeCraftLeaseAction = "acquire" | "release" | "request-handoff" | "handoff"
type ActionBody = { generation?: string; request_id?: string }

export interface NativeLeaseStatusInput {
  view: NativeCraftLeaseView
  mayEdit: boolean
  pending?: boolean
  /** Server-confirmed request for this holder and generation. */
  requested?: boolean
  /** Editing was asked for; the editor that can be written in is not open yet. */
  opening?: boolean
  onStopAgent?(): void
  onAction(action: NativeCraftLeaseAction, body: ActionBody): void
  /** The signed-in person's user id. */
  self?: string
}
export interface NativeLeaseStatus {
  tone: CraftStatusTone
  text: string
  note: React.ReactNode
  actions: CraftStatusAction[]
  holderText: string | null
  since: string | null
}

/** The lock's state and actions for the Craft status bar. Advisory only: every
 * action is still authorized and fenced by the server; the status never
 * contains the private admission bearer. */
export function useNativeLeaseStatus({ view, mayEdit, pending = false, requested = false, opening = false, onAction, onStopAgent, self }: NativeLeaseStatusInput): NativeLeaseStatus {
  // The same person in another editor session: typically the tab this one
  // replaced by a reload. Its lease is renewed only while that editor is
  // connected, so a closed tab frees it within the TTL; say so instead of
  // offering to "ask" oneself.
  const otherSession = Boolean(self) && view.holder?.kind === "human" && !view.mine && (view.holder.actor_id === `user:${self}` || view.holder.actor_id === self)
  // That other session's connection closed (a closed panel, a reload, a dropped network): nothing to ask.
  // It is not taken over before its lease lapses, in case it was only a short drop; Edit comes back then.
  const ended = otherSession && view.holder?.live === false
  // That editor is connected and renews its lease: nothing is released by a countdown, so none is shown (D5).
  const connected = otherSession && view.holder?.live === true
  const releaseIn = useSecondsUntil(otherSession && !connected ? view.expires_at ?? null : null)
  const generation = validNativeVersion(view.generation) && view.generation !== "0" ? view.generation : undefined
  const mine = mayEdit && view.mine && view.can_write && generation !== undefined
  const name = view.holder?.display_name.trim() || (view.holder?.kind === "agent" ? "Agent" : "Someone")
  const holderText = ended ? EARLIER_SESSION_ENDING : otherSession ? "You are editing in another tab or window" : view.holder ? view.mine ? opening ? OPENING_TO_EDIT : "You are editing" : `${name} is editing` : null
  const since = view.acquired_at && Number.isFinite(Date.parse(view.acquired_at)) ? new Date(view.acquired_at).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" }) : null

  const [tone, text]: [CraftStatusTone, string] = ended ? ["off", `View only · ${EARLIER_SESSION_ENDING.toLowerCase()}`]
    : otherSession ? ["other", "You are editing in another tab or window"]
    : opening && mayEdit && (view.mine ? view.can_write : !view.holder) ? ["other", OPENING_TO_EDIT]
    : mayEdit && view.mine && !view.can_write ? ["other", "Read-only · local draft kept"]
      : view.mine && mayEdit ? ["editing", "Editing"]
        : view.holder && !view.mine ? ["other", `${name} is editing · view only`]
          : ["off", "View only"]

  const actions: CraftStatusAction[] = []
  if (mayEdit && !view.holder) actions.push({ key: "acquire", label: LEASE_LABELS.acquire, variant: "primary", disabled: pending, hint: TAKE_OVER_HINT, onClick: () => onAction("acquire", {}) })
  if (mayEdit && view.holder && !view.mine && !ended) actions.push({ key: "request", label: requested ? LEASE_LABELS.requested : otherSession ? LEASE_LABELS.requestOtherTab : LEASE_LABELS.request, variant: "primary", disabled: pending || requested, onClick: () => onAction("request-handoff", {}) })
  if (mayEdit && view.holder?.kind === "agent" && view.can_stop_agent === true && onStopAgent) actions.push({ key: "stop-agent", label: LEASE_LABELS.stopAgent(view.holder.display_name.trim() || "agent"), variant: "ghost", disabled: pending, onClick: onStopAgent })
  if (mine) {
    actions.push({ key: "release", label: LEASE_LABELS.release, variant: "outline", disabled: pending, hint: HAND_BACK_HINT, onClick: () => onAction("release", { generation }) })
    for (const request of view.handoff_requested_by) actions.push({ key: `handoff:${request.request_id}`, label: LEASE_LABELS.handoff(request.display_name.trim() || (request.kind === "agent" ? "Agent" : "User")), variant: "outline", disabled: pending, onClick: () => onAction("handoff", { generation, request_id: request.request_id }) })
  }

  const note = <>
    {mayEdit && view.holder?.kind === "agent" && !view.mine && !ended && !requested && (
      <span className="text-xs">An agent is editing. When it finishes, choose Edit if available.</span>
    )}
    {otherSession && !ended && !connected && <span role="status">{releaseIn !== null && releaseIn > 0 ? `If you closed or reloaded it, editing is released within ${releaseIn} s.` : "Waiting for the other tab to release editing…"}</span>}
    {mayEdit && view.holder && !view.mine && !ended && <span data-slot="handoff-request-status" aria-live="polite" aria-atomic="true" role={requested ? "status" : undefined}>{requested ? view.holder.kind === "agent" ? "Request recorded. An agent does not hand over editing by itself." : "Waiting for the handover." : ""}</span>}
  </>
  return { tone, text, note, actions, holderText, since }
}

interface InlineAccess {
  verified: boolean
  retainedBuffer: boolean
  calculationBlocked: boolean
  disconnected: boolean
  appOff: boolean
}

/** The lock controls. "bar": the Craft status bar above the editor. "popover": inside a status popover (the Artifacts frame), not a row above the editor. "inline": one line in the bar of the panel beside the chat. */
export function NativeCraftLeaseBar({ variant = "bar", editElsewhere = false, inlineAccess, ...input }: NativeLeaseStatusInput & { variant?: "bar" | "popover" | "inline"; /** The host shows Edit itself (`LeaseEdit`), so it is not repeated here. */ editElsewhere?: boolean; inlineAccess?: InlineAccess }) {
  const missingPermission = inlineAccess?.verified && input.view.can_edit === false &&
    !inlineAccess.retainedBuffer && !inlineAccess.calculationBlocked && !inlineAccess.disconnected && !inlineAccess.appOff
  const status = useNativeLeaseStatus(input)
  const pending = input.pending ?? false
  if (variant === "bar") return <CraftStatusBar tone={status.tone} text={status.text} note={status.note} actions={status.actions} busy={pending} />
  const buttons = status.actions.filter(action => !(editElsewhere && action.key === "acquire")).map(action => <CraftStatusActionButton key={action.key ?? action.label} action={action} />)
  return <div role="toolbar" aria-label="Document editing" aria-busy={pending} className={variant === "popover" ? "flex w-full flex-wrap items-center gap-1.5 text-sm" : "flex min-w-0 flex-wrap items-center gap-1.5 text-xs"}>
    {variant === "inline"
      // Name the holder for screen readers even when the panel has room only for the icon.
      ? input.view.holder && status.holderText && <span className="inline-flex shrink-0 items-center text-muted-foreground" title={status.holderText}>
        {input.view.holder.kind === "agent" ? <Bot className="size-4" aria-hidden /> : <UserRound className="size-4" aria-hidden />}<span className="sr-only">{status.holderText}</span>
      </span>
      : <span className="flex w-full items-center gap-2 font-medium"><span aria-hidden data-slot="craft-status-dot" data-tone={status.tone} className={`size-2 shrink-0 rounded-full ${status.tone === "editing" ? "bg-success" : status.tone === "other" ? "bg-warn" : "bg-muted-foreground/50"}`} />{status.text}{status.since ? ` · since ${status.since}` : ""}</span>}
    {variant === "inline" && missingPermission && <span>View only. Ask the owner for edit access.</span>}
    {variant === "popover" ? <span className="text-muted-foreground">{status.note}</span> : status.note}
    {buttons}
  </div>
}

/** Whole seconds until `iso` (ticking once a second), or null without a valid time. */
function useSecondsUntil(iso: string | null): number | null {
  const at = iso ? Date.parse(iso) : NaN
  const [now, setNow] = React.useState(() => Date.now())
  React.useEffect(() => {
    if (!Number.isFinite(at)) return
    setNow(Date.now())
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [at])
  return Number.isFinite(at) ? Math.max(0, Math.ceil((at - now) / 1000)) : null
}
