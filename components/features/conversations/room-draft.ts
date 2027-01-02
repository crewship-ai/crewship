/** Where a room keeps what one person has written in its box and not sent (this tab only). */
export const roomDraftKey = (workspaceId: string, userId: string, roomId: string) =>
  JSON.stringify(["workspace-conversation-draft", workspaceId, userId, roomId])

/** Leaves a text in the box of a room that is about to open. */
export function leaveInRoomBox(workspaceId: string, userId: string, roomId: string, text: string): void {
  try { sessionStorage.setItem(roomDraftKey(workspaceId, userId, roomId), JSON.stringify({ text, pending: null })) } catch { /* Storage may be unavailable. */ }
}
