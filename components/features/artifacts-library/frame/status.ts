import { AlertTriangle, Bot, Check, Clock, CloudOff, Info, Lock, LockOpen, Pencil, RotateCcw, type LucideIcon } from "lucide-react"
import type { StatusTone } from "@/lib/format-status"

/**
 * The status chip's vocabulary: the one place in an open artifact that says
 * who can do what right now. A kind reports one key from its own backend
 * state; it never invents one. Colour rule (Harbor 2 v87): green live,
 * grey saved or read-only, amber stale or held by someone else, violet an
 * agent or a proposal, red an error or conflict.
 */
export type FrameStatusKey =
  | "live" | "saving" | "saved" | "offline" | "readonly" | "free" | "editing" | "held"
  | "agent" | "proposal" | "draft" | "stale" | "refreshing" | "unconfirmed" | "error"
  | "sample" | "fixed"

export interface FrameStatusDef {
  tone: StatusTone
  /** "dot" pulses (live), "spin" turns (in flight); otherwise a lucide glyph. */
  icon: "dot" | "spin" | LucideIcon
  label: string
  detail: string
}

export const FRAME_STATUS: Record<FrameStatusKey, FrameStatusDef> = {
  live: { tone: "success", icon: "dot", label: "Live", detail: "Everyone sees changes as they happen." },
  // Saving… stays until the server confirms the write; only then Saved.
  saving: { tone: "muted", icon: "spin", label: "Saving…", detail: "Your last change is on its way. It is not saved until the server confirms it." },
  saved: { tone: "muted", icon: Check, label: "Saved", detail: "The server confirmed your last change as the latest version." },
  offline: { tone: "warn", icon: CloudOff, label: "Waiting for connection", detail: "Changes stay on this device and send when Crewship is back." },
  readonly: { tone: "muted", icon: Lock, label: "Read-only", detail: "You can read this artifact. Ask its owner for edit access." },
  free: { tone: "success", icon: LockOpen, label: "Free to edit", detail: "Nobody is editing. Take the lock to edit." },
  editing: { tone: "blue", icon: Pencil, label: "You are editing", detail: "Others see a read-only preview until you release." },
  held: { tone: "warn", icon: Lock, label: "Someone is editing", detail: "You see a read-only preview until they release." },
  agent: { tone: "purple", icon: Bot, label: "Agent working", detail: "An agent holds the lock and edits. Every save is a new version." },
  proposal: { tone: "purple", icon: Bot, label: "Proposal waiting", detail: "Changes wait for your review. The file is unchanged until you accept." },
  draft: { tone: "warn", icon: RotateCcw, label: "Recovered draft", detail: "This browser kept a local draft. Nothing was overwritten." },
  stale: { tone: "warn", icon: Clock, label: "Stale", detail: "The last refresh did not succeed. Values keep their last confirmed state." },
  refreshing: { tone: "muted", icon: "spin", label: "Refreshing…", detail: "Showing the last confirmed data until the run finishes." },
  unconfirmed: { tone: "warn", icon: AlertTriangle, label: "Not confirmed yet", detail: "Crewship has not confirmed your last edits yet. Keep this page open until it does." },
  error: { tone: "danger", icon: AlertTriangle, label: "Error", detail: "Something failed. Nothing was changed." },
  // A Dashboard's own datasets.json: what the author states, never a server measurement.
  sample: { tone: "warn", icon: Info, label: "Sample data", detail: "The author marked these values as sample data, not measurements." },
  fixed: { tone: "muted", icon: Info, label: "Fixed data", detail: "A fixed snapshot with no automatic refresh." },
}

/** What a kind reports: a key, optionally a more precise label or detail ("Jana is editing"). */
export interface FrameStatus {
  key: FrameStatusKey
  label?: string
  detail?: string
  /** Something about the document needs care: shown in the icon and colour too, as a phone has room for no text. */
  warn?: boolean
}

export const statusInfo = (status: FrameStatus): FrameStatusDef & { key: FrameStatusKey } => ({
  ...FRAME_STATUS[status.key], key: status.key,
  ...(status.label ? { label: status.label } : {}),
  ...(status.detail ? { detail: status.detail } : {}),
  ...(status.warn ? { tone: "warn", icon: AlertTriangle } : {}),
})

export const STATUS_INFO_ICON = Info

/** The native Craft editor's own state, as the host knows it (native-craft-editor-host). */
export interface CraftHostState {
  /** The server confirmed read access and the editor opened. */
  ready: boolean
  /** It is proven that this person may no longer read the document. */
  accessRemoved?: boolean
  /** The save coordinator's phase: saving, saved, draft, uncertain… */
  phase?: string
  /** The last save the server acknowledged; set only after its reply. */
  savedVersion?: string
  dirty: boolean
  /** The server holds everything typed; only the copy in this browser could not be removed, so `dirty` still guards leaving. */
  unretired?: boolean
  canEdit: boolean
  /** The caller holds the lease and the editor is writable. */
  editing: boolean
  holder: { kind: "human" | "agent"; name: string } | null
  holderIsMe: boolean
  openProposals: number
  recoveredDrafts: number
  /** The network is gone: what became of the unsaved changes, in the editor's words. */
  offlineText?: string
  /** The connection is back and the editing held before is being taken again. */
  resuming?: boolean
  /** A Sheet whose formulas have no usable results. */
  calculation?: { state: "calculating" | "blocked" | "confirmed"; message?: string }
}

/** The editor's offline sentences (offlineFor in native-craft-editor-host), short enough for the header; the popover says the rest. */
const OFFLINE_STATUS: Record<string, FrameStatus> = {
  "Offline · not saved yet": { key: "offline", label: "Offline · not saved yet", detail: "Your last changes are not saved anywhere yet. Keep this tab open.", warn: true },
  "Offline · a copy is in this browser. Recent changes may be missing.": { key: "offline", label: "Offline · recent changes not kept yet", detail: "A copy is in this browser. Recent changes may be missing. Keep this tab open.", warn: true },
  "Offline · your changes are kept in this browser": { key: "offline", label: "Offline · kept in this browser", detail: "Your changes are kept in this browser, not on the server yet." },
  "Offline. Typing is paused.": { key: "offline", label: "Offline. Typing is paused.", detail: "Nothing you type now gets into the document.", warn: true },
  "Offline. Typing is paused. Your earlier changes are kept in this browser.": { key: "offline", label: "Offline. Typing is paused.", detail: "Nothing you type now gets into the document. Your earlier changes are kept in this browser.", warn: true },
  "Reconnecting…": { key: "refreshing", label: "Reconnecting…", detail: "The connection is back. Crewship is checking your access." },
  "Offline · reconnecting when the network is back": { key: "offline", label: "Offline", detail: "Nothing is waiting to be saved. Crewship reconnects when the network is back." },
}

/**
 * The chip for a native Word or Sheet. The lost connection first. Then strongest first: what
 * the person typed here and the server does not have yet, a waiting proposal, a recovered draft, then who holds the
 * lock. Saved only once the server acknowledged a version.
 */
export function craftFrameStatus(state: CraftHostState): FrameStatus | null {
  const status = craftBaseStatus(state)
  // The mark stays small, beside what the person is doing.
  if (state.calculation?.state !== "confirmed" || !status || !["saved", "editing", "free", "readonly"].includes(status.key)) return status
  return { ...status, label: `${status.label ?? FRAME_STATUS[status.key].label} · check totals`, detail: state.calculation.message, warn: true }
}

function craftBaseStatus(state: CraftHostState): FrameStatus | null {
  if (state.accessRemoved) return { key: "error", label: "Access removed", detail: "You can no longer read this document." }
  // The connection comes before everything else, and also while the editor is closed for it: only here is it said.
  if (state.offlineText) return OFFLINE_STATUS[state.offlineText] ?? { key: "offline", label: state.offlineText }
  if (state.resuming) return { key: "refreshing", label: "Reconnecting…", detail: "The connection is back. Your editing continues in a moment." }
  if (!state.ready) return null
  const detail = state.calculation?.message
  if (state.calculation?.state === "calculating") return { key: "refreshing", label: "Calculating…", detail }
  if (state.calculation?.state === "blocked") return { key: "stale", label: "Not calculated", detail }
  // A proposal and a kept draft have their own rows under the bar; what is being typed now would otherwise look safe.
  if (state.editing) {
    if (state.phase === "uncertain") return { key: "unconfirmed" }
    if (state.phase === "saving") return { key: "saving" }
    if (state.dirty && !state.unretired) return { key: "unconfirmed", ...(state.recoveredDrafts > 0 || state.openProposals > 0 ? { label: "Unsaved changes" } : {}) }
  }
  if (state.openProposals > 0) return { key: "proposal", label: state.openProposals === 1 ? "Proposal waiting" : `${state.openProposals} proposals waiting` }
  if (state.recoveredDrafts > 0) return { key: "draft" }
  if (state.phase === "uncertain") return { key: "unconfirmed" }
  if (state.phase === "saving") return { key: "saving" }
  if (state.holder && !state.holderIsMe) {
    return state.holder.kind === "agent"
      ? { key: "agent", label: `${state.holder.name} is editing` }
      : { key: "held", label: `${state.holder.name} is editing` }
  }
  if (state.editing) {
    if (state.phase === "saved" && state.savedVersion) return { key: "saved", label: `Saved · v${state.savedVersion}` }
    if (state.unretired) return { key: "saved", detail: "The server has your last change. A copy of it stays in this browser for now." }
    return { key: "editing" }
  }
  if (!state.canEdit) return { key: "readonly" }
  return { key: "free" }
}
