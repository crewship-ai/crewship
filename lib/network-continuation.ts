/** The message Crewship queues in a chat once an approved site is live
 *  (internal/chatqueue/network_waits.go). It runs under the sender's
 *  authority, but nobody typed it, so the transcript shows it as a notice. */
export const NETWORK_CONTINUATION_TEXT = "The requested network access is active. Continue the work that was waiting for it."

/** The server saves it as `msg_network_<queue item>` (conversation.NetworkContinuationMessageID);
 *  a person's message never gets that id, so typing the same words stays a normal message. */
const NETWORK_CONTINUATION_ID_PREFIX = "msg_network_"

export function isNetworkContinuation(text: string, messageIds: Array<string | undefined>): boolean {
  return text.trim() === NETWORK_CONTINUATION_TEXT && messageIds.some((id) => Boolean(id?.startsWith(NETWORK_CONTINUATION_ID_PREFIX)))
}
