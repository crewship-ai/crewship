import { SHEET_CONSENT_STALE } from "./artifact-refusal"

/** The note the server stores after a message it saved but did not run (history id notrun-<message id>). */
export const NOT_RUN_PREFIX = "notrun-"

/**
 * The saved message that Send again can run: the last not-run note, while no agent reply follows it.
 * A message that waits for a free run place starts on its own, until a later note that names it
 * (credwait-<what happened>-<message id>) ends its wait.
 */
export function resendableNotRun(turns: readonly { id: string; role: string; metadata?: Record<string, unknown> }[]): string | undefined {
  const waitEnded = new Set<string>()
  for (let i = turns.length - 1; i >= 0; i--) {
    const turn = turns[i]
    if (turn.role === "assistant") return undefined
    const ended = turn.role === "system" ? /^credwait-[a-z]+-(.+)$/.exec(turn.id)?.[1] : undefined
    if (ended) waitEnded.add(ended)
    if (turn.id.startsWith(NOT_RUN_PREFIX) && waitsForPlace(turn.metadata) && !waitEnded.has(turn.id.slice(NOT_RUN_PREFIX.length))) return undefined
    if (turn.role === "system" && turn.id.startsWith(NOT_RUN_PREFIX) && turn.id.length > NOT_RUN_PREFIX.length) return turn.id.slice(NOT_RUN_PREFIX.length)
  }
  return undefined
}

/** The server starts this saved message itself once the crew or the server has a free place. */
export function waitsForPlace(metadata: Record<string, unknown> | undefined): boolean {
  return metadata?.waiting_for_place === true
}

/** Shown when the server's not-run event came without words of its own. */
export const NOT_RUN_FALLBACK = "Your message is saved but did not run. Send it again when the agent can run."

/**
 * The saved message an event says was not run: agent_busy, error and crew_provisioning carry
 * {message_id, status: "not_run"} or a not_run_reason. Without a message id the server kept nothing.
 */
export function notRunMessage(metadata: Record<string, unknown> | undefined): string | undefined {
  const id = metadata?.message_id
  if (typeof id !== "string" || !id || id.length > 128) return undefined
  return metadata?.status === "not_run" || typeof metadata?.not_run_reason === "string" ? id : undefined
}

/** The crew's environment image is gone: only a rebuild helps, so the live note is the card that offers it. */
export function isEnvironmentMissing(metadata: Record<string, unknown> | undefined): boolean {
  return metadata?.reason === "environment_missing"
}

export function staleSheetOfNotRun(metadata: Record<string, unknown> | undefined): string | undefined {
  const refs = metadata?.artifact_refs
  if (metadata?.reason !== SHEET_CONSENT_STALE || !Array.isArray(refs) || refs.length !== 1) return undefined
  const id: unknown = refs[0]?.page_id
  return typeof id === "string" && /^[A-Za-z0-9_.@-]{1,128}$/.test(id) ? id : undefined
}

/** Older transcripts persisted the bridge notice without its live event code. */
export function lostRunNotice(content: string): boolean {
  return /^(?:Your message was saved but did not run\. )?(?:The agent|The previous turn in this chat) is held by a run the server lost track of \(work item /.test(content)
}

export function savedBehindRun(id: string, metadata: Record<string, unknown> | undefined, content: string): boolean {
  return id.startsWith(NOT_RUN_PREFIX) && (metadata?.code === "held_for_reconciliation" || lostRunNotice(content))
}
