/** A window event, so the composer can say an attachment was stored without pulling in the realtime hooks. */
export const CHAT_ATTACHMENTS_CHANGED = "crewship:chat-attachments-changed"
export const FILES_LIVE_DEBOUNCE_MS = 500

/** The composer stored (or removed) an attachment in this chat. */
export function announceChatAttachments(chatId: string): void {
  if (typeof window === "undefined") return
  window.dispatchEvent(new CustomEvent(CHAT_ATTACHMENTS_CHANGED, { detail: { chatId } }))
}
