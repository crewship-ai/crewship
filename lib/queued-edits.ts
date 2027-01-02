/**
 * The words of a queued message that is being taken back for editing.
 *
 * Edit asks the server to remove the message from the queue, and only then may
 * the text go back to the box. Between the two the server may already have
 * deleted it while this page has left the chat, been reloaded or lost its
 * connection, so the words are kept here first, per person and chat, until it
 * is certain where the message is: still queued, in the conversation, or back
 * in the box. Nothing here is ever sent.
 */
export interface QueuedEdit {
  userId: string
  sessionId: string
  itemId: string
  requestId: string
  content: string
}

const PREFIX = "crewship:queued-edit:v1:"
const keyOf = (e: Pick<QueuedEdit, "userId" | "sessionId" | "itemId">) => PREFIX + JSON.stringify([e.userId, e.sessionId, e.itemId])
// This page's own copies: they cover a browser that stores nothing.
const mine = new Map<string, QueuedEdit>()

function parse(raw: string | null): QueuedEdit | null {
  try {
    const v = raw ? JSON.parse(raw) as Partial<QueuedEdit> : null
    return v && [v.userId, v.sessionId, v.itemId, v.requestId, v.content].every((field) => typeof field === "string") ? v as QueuedEdit : null
  } catch {
    return null
  }
}

export function keepQueuedEdit(edit: QueuedEdit): void {
  mine.set(keyOf(edit), edit)
  if (!edit.userId) return
  try { localStorage.setItem(keyOf(edit), JSON.stringify(edit)) } catch { /* this page still has it */ }
}

export function dropQueuedEdit(edit: Pick<QueuedEdit, "userId" | "sessionId" | "itemId">): void {
  mine.delete(keyOf(edit))
  try { localStorage.removeItem(keyOf(edit)) } catch { /* storage unavailable */ }
}

/** The edits of this person in this chat whose outcome is not known yet. */
export function queuedEdits(userId: string, sessionId: string): QueuedEdit[] {
  const found = new Map<string, QueuedEdit>()
  for (const [key, edit] of mine) if (edit.userId === userId && edit.sessionId === sessionId) found.set(key, edit)
  if (!userId) return [...found.values()]
  try {
    const prefix = PREFIX + JSON.stringify([userId, sessionId]).slice(0, -1) + ","
    for (let i = 0; i < localStorage.length; i++) {
      const key = localStorage.key(i)
      const edit = key?.startsWith(prefix) ? parse(localStorage.getItem(key)) : null
      if (key && edit) found.set(key, edit)
    }
  } catch { /* storage unavailable */ }
  return [...found.values()]
}
