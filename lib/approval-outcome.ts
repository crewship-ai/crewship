// What to say after an approval is saved. The server adds `queue_paused` when
// the run it releases stays parked until an administrator resumes the queue.

export const APPROVED_QUEUE_PAUSED = "Approved. Waiting for an administrator to resume the queue."

/** A decision made through a hook: refused, saved, or saved with what the server said about the queue. */
export type DecisionResult = boolean | { queuePaused: boolean }

/** Undefined from an older server. The decision is saved, so an unreadable answer is not an error. */
export async function readQueuePaused(res: Response): Promise<boolean | undefined> {
  try {
    const body = (await res.json()) as { queue_paused?: unknown } | null
    return typeof body?.queue_paused === "boolean" ? body.queue_paused : undefined
  } catch {
    return undefined
  }
}

export function savedDecision(queuePaused: boolean | undefined): DecisionResult {
  return queuePaused === undefined ? true : { queuePaused }
}

export function approvedText(result: DecisionResult | { queuePaused?: boolean }): string {
  return typeof result === "object" && result.queuePaused === true ? APPROVED_QUEUE_PAUSED : "Approved"
}
