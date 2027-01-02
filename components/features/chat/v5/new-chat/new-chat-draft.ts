import type { FirstSendAttempt } from "./first-send"
import type { RoomSendAttempt } from "./room-send"

/**
 * What a person has written on the New chat page and not sent. The page has no
 * chat to keep it under yet, so it lives in this tab's sessionStorage: it
 * survives a reload and the trip to the login page, and two New chat tabs do
 * not write over each other. Files cannot be kept; their names are, so the
 * page can ask for them again instead of sending without them.
 */
export interface NewChatDraft {
  text: string
  recipient: string
  /** The agent the person picked, or null for the page's own choice. */
  agentId: string | null
  fileNames: string[]
  /** A send whose answer never came: the next one continues it. */
  attempt: FirstSendAttempt | null
  room: RoomChoice | null
  /** The same for a send to people: the next one opens the room the first try made. */
  roomAttempt: RoomSendAttempt | null
  /** The tab had no room for all of the text beside the key of its send: `text` is only its beginning, or nothing. */
  cut?: true
}

/** Who a message to people is for: a person, a group's members, or a new channel. */
export interface RoomChoice {
  personId: string
  members: string[]
  channelName: string
  visibility: "public" | "private"
  channelAgents: string[]
  channelMembers: string[]
}

/** One person's draft for one address of the page (a named agent keeps its own). */
export const newChatDraftKey = (userId: string, workspaceId: string, wantedAgent: string | null) =>
  "crewship.newChatDraft.v1:" + JSON.stringify([userId, workspaceId, wantedAgent])

const text = (v: unknown) => typeof v === "string" ? v : ""
const texts = (v: unknown) => Array.isArray(v) ? v.filter((n): n is string => typeof n === "string") : []

export function readNewChatDraft(key: string): NewChatDraft | null {
  try {
    const v = JSON.parse(sessionStorage.getItem(key) ?? "null") as Partial<NewChatDraft> | null
    if (!v || typeof v.text !== "string" || !(v.text.trim() || v.roomAttempt || (v.cut && v.attempt))) return null
    const a = v.attempt
    const r = v.room
    const t = v.roomAttempt
    return {
      text: v.text,
      recipient: typeof v.recipient === "string" ? v.recipient : "agent",
      agentId: typeof v.agentId === "string" ? v.agentId : null,
      fileNames: texts(v.fileNames),
      attempt: a && typeof a.key === "string" && typeof a.agentId === "string" ? { key: a.key, agentId: a.agentId, text: typeof a.text === "string" ? a.text : null } : null,
      room: r ? { personId: text(r.personId), members: texts(r.members), channelName: text(r.channelName), visibility: r.visibility === "private" ? "private" : "public", channelAgents: texts(r.channelAgents), channelMembers: texts(r.channelMembers) } : null,
      roomAttempt: t && typeof t.key === "string" && typeof t.target?.kind === "string" ? t : null,
      ...(v.cut === true ? { cut: true } : {}),
    }
  } catch {
    return null
  }
}

const RECIPIENTS = ["agent", "person", "group", "channel"]

/** Only the fields and choices the page can read back, nothing else a caller passes. */
function stored(draft: NewChatDraft): NewChatDraft {
  const r = draft.room
  return {
    text: draft.text,
    recipient: RECIPIENTS.find((known) => known === draft.recipient) ?? "agent",
    agentId: draft.agentId,
    fileNames: draft.fileNames,
    attempt: draft.attempt,
    room: r && {
      personId: r.personId, members: r.members, channelName: r.channelName, visibility: r.visibility === "private" ? "private" : "public",
      channelAgents: r.channelAgents, channelMembers: r.channelMembers,
    },
    roomAttempt: draft.roomAttempt,
    ...(draft.cut ? { cut: true } : {}),
  }
}

/** Room for the key of a send, held from the first word where there is any: the storage may
 *  fill up before Send. Longer than a key with its agent. */
const ROOM_FOR_KEY = " ".repeat(200)

/** Writes what fits. False when nothing did: then what was stored before stays. */
function put(key: string, value: string): boolean {
  try { sessionStorage.setItem(key, value); return true } catch { return false }
}

/** The first `length` units of a text, without a part of a character: an accent or an emoji may take several. */
function beginningOf(whole: string, length: number): string {
  if (typeof Intl.Segmenter !== "function") return whole.slice(0, length).replace(/[\uD800-\uDBFF]$/, "")
  return whole.slice(0, new Intl.Segmenter().segment(whole).containing(length)?.index ?? length)
}

/**
 * Keeps the draft. In a full storage the key of a send goes before the end of
 * the text: without it, Send after a reload would start a second chat.
 */
export function writeNewChatDraft(key: string, draft: NewChatDraft): void {
  const { attempt } = draft
  if (!draft.text.trim() && !draft.roomAttempt && !(draft.cut && attempt)) return forgetNewChatDraft(key)
  const whole = JSON.stringify(stored(draft))
  if (!attempt) {
    if (!put(key, whole + ROOM_FOR_KEY)) put(key, whole)
    return
  }
  // Without what was asked, the next send checks what the first one saved.
  const unasked = { ...draft, attempt: { ...attempt, text: null } }
  if (put(key, whole) || put(key, JSON.stringify(stored(unasked)))) return
  const beginning = (length: number) => put(key, JSON.stringify(stored({ ...unasked, text: beginningOf(draft.text, length), cut: true })))
  if (!beginning(0)) return
  // The longest beginning that fits; the last one written is the longest.
  for (let fits = 0, over = draft.text.length; over - fits > 1;) {
    const length = Math.floor((fits + over) / 2)
    if (beginning(length)) fits = length
    else over = length
  }
}

export function forgetNewChatDraft(key: string): void {
  try { sessionStorage.removeItem(key) } catch { /* storage unavailable */ }
}
