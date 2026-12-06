/** The message Crewship queues in a chat once an approved site is live
 *  (internal/chatqueue/network_waits.go). It runs under the sender's
 *  authority, but nobody typed it, so the transcript shows it as a notice. */
export const NETWORK_CONTINUATION_TEXT = "The requested network access is active. Continue the work that was waiting for it."

export function isNetworkContinuation(text: string): boolean {
  return text.trim() === NETWORK_CONTINUATION_TEXT
}
