import type { WSMessage } from "@/hooks/use-websocket"

/**
 * Chat messages handed to the socket that the server has not confirmed yet.
 *
 * The box is emptied when a message is handed over, but that proves nothing: a
 * laptop that slept, a restarting server or a dead connection swallows it. Each
 * one is therefore kept here, with the exact frame, until the server says it
 * has it, and goes out again when the chat is next connected, also after a
 * reload or a sign-in. The server accepts a client_message_id once (it
 * remembers it for 30 days), so a repeat never runs or saves twice.
 *
 * They go out one at a time, each after the answer to the one before: that
 * keeps their order, and leaves no doubt which one an answer is about.
 *
 * Kept per person and chat, one storage entry per message, so tabs do not
 * overwrite each other. Without storage the copy in this page still covers a
 * reconnect.
 */
export interface UnconfirmedSend {
  userId: string
  sessionId: string
  clientMessageId: string
  receiptId?: string
  content: string
  metadata?: Record<string, unknown>
  frame: WSMessage
  /** Written while the agent answered: shown by the queue, not as a turn. */
  queued: boolean
  at: number
  /** The person pressed Stop before it was confirmed: it never goes out again by itself. */
  stopped?: boolean
  /** It waits for others and has not gone to any server yet. */
  unsent?: true
  /** The server it first went to recognises a repeat. Without this it may be
   *  saved there under no id, so it never goes out again by itself. */
  dedupeAtSend?: true
  /** Settled, or its words are back in the box: no tab sends or returns it any
   *  more. A record with this is only a trace of its id, without what it said. */
  returned?: boolean
}

/** A message left behind by an earlier page is sent by itself only while the
 *  person can still be expecting it. An older one goes back to the box. */
export const RESEND_WINDOW_MS = 60 * 60 * 1000

/** Nothing goes out by itself after this, not even from a page left open: far
 *  inside the time the server still recognises a repeat. */
export const MAX_RESEND_AGE_MS = 24 * 60 * 60 * 1000

/** How long an unanswered send holds back the next. Longer than the server
 *  itself waits for another copy of the same send (30 s). */
export const ANSWER_WAIT_MS = 45 * 1000

/** The server forgets a client_message_id after this long, so a repeat would no longer be recognised. */
export const FORGET_AFTER_MS = 30 * 24 * 60 * 60 * 1000

/** How long an open tab has to say that it still waits for an answer. */
export const TAB_ANSWER_MS = 1000

const PREFIX = "crewship:unconfirmed-send:v1:"
const TABS = "crewship:unconfirmed-send:v1"
const keyOf = (s: Pick<UnconfirmedSend, "userId" | "sessionId" | "clientMessageId">) => PREFIX + JSON.stringify([s.userId, s.sessionId, s.clientMessageId])

function parse(raw: string | null): UnconfirmedSend | null {
  try {
    const v = raw ? JSON.parse(raw) as Partial<UnconfirmedSend> : null
    return v && typeof v.userId === "string" && typeof v.sessionId === "string" && typeof v.clientMessageId === "string" &&
      typeof v.content === "string" && typeof v.at === "number" && typeof v.frame?.type === "string" ? v as UnconfirmedSend : null
  } catch {
    return null
  }
}

/** Whether an answer naming these receipts or ids is about this send. */
export function answers(send: UnconfirmedSend, ids: readonly (string | undefined)[]): boolean {
  return ids.includes(send.clientMessageId) || (send.receiptId !== undefined && ids.includes(send.receiptId))
}

/** Where a send stays when its record finds no room: its box, as stored. */
export interface OtherCopy {
  hold: (id: string, send: UnconfirmedSend) => void
  release: (id: string) => void
  /** Those held by this page, also from a chat that was left since. */
  held: () => Iterable<[string, UnconfirmedSend]>
}

/** One page's view of them. */
export function createUnconfirmedSends(otherCopy?: OtherCopy) {
  const mine = new Map<string, UnconfirmedSend>()
  // Handed to the connection that is open now, and when. Each goes out once per connection.
  // Measured by a clock that setting the computer's time does not move.
  const handedOver = new Map<string, number>()
  // What is still to go out on it, null until the chat is connected and may send.
  let toSend: Set<string> | null = null
  let begun = false
  // Stopped sends this page gives back: Stop was pressed here, or no tab that
  // is open still waits for the server's answer. Until then it may be saved.
  const toReturn = new Set<string>()
  const asking = new Map<string, ReturnType<typeof setTimeout>>()
  // Those that first went out on the connection open now.
  const firstHere = new Map<string, UnconfirmedSend>()
  // Over for this page, and when each was written: what storage still holds may
  // be older. The same words sent again have a later time.
  const over = new Map<string, number>()
  // Back in the box here, but the browser could not save the box: the record
  // stays as the only lasting copy, and no tab sends it.
  const inBox = new Set<string>()
  let channel: BroadcastChannel | null = null
  let mayReturn: () => void = () => {}

  const list = (userId: string | undefined, sessionId: string): UnconfirmedSend[] => {
    const found = new Map<string, UnconfirmedSend>()
    if (userId) {
      try {
        const prefix = PREFIX + JSON.stringify([userId, sessionId]).slice(0, -1) + ","
        for (let i = 0; i < localStorage.length; i++) {
          const key = localStorage.key(i)
          const send = key?.startsWith(prefix) ? parse(localStorage.getItem(key)) : null
          if (key && send) found.set(key, send)
        }
      } catch { /* storage unavailable: this page's own copies remain */ }
      for (const [key, send] of otherCopy?.held() ?? []) if (send.userId === userId && send.sessionId === sessionId && !found.has(key)) found.set(key, send)
    }
    for (const [key, send] of mine) {
      if (send.userId !== (userId ?? "") || send.sessionId !== sessionId) continue
      // Another tab may have stopped it, or given its words back.
      const kept = found.get(key)
      if (kept?.returned) continue
      if (kept?.stopped) send.stopped = true
      // Or sent it for the first time.
      if (kept && !kept.unsent) delete send.unsent
      if (kept?.dedupeAtSend) send.dedupeAtSend = true
      found.set(key, send)
    }
    return [...found.entries()].filter(([key, send]) => !send.returned && !(send.at <= (over.get(key) ?? -Infinity))).map(([, send]) => send).sort((a, b) => a.at - b.at)
  }

  /**
   * Tells the other tabs that a send is over: one of them may hold a copy that
   * it would send again. Written over the record, never after removing it: the
   * trace is shorter, so it fits a full storage, and if it cannot be written
   * the record stays and still says that the send was handed over.
   */
  const leaveTrace = (send: UnconfirmedSend): void => {
    if (!send.userId) return
    const { userId, sessionId, clientMessageId, receiptId, at, queued } = send
    const trace: UnconfirmedSend = { userId, sessionId, clientMessageId, receiptId, at, queued, content: "", frame: { type: send.frame.type }, stopped: send.stopped, returned: true }
    try { localStorage.setItem(keyOf(send), JSON.stringify(trace)) } catch { /* the open tabs were told */ }
  }

  const forget = (send: UnconfirmedSend, confirmed = false): void => {
    // Written in another tab, or stopped in one: that tab does not see this answer.
    const elsewhere = send.stopped || !mine.has(keyOf(send))
    mine.delete(keyOf(send))
    toSend?.delete(keyOf(send))
    toReturn.delete(keyOf(send))
    inBox.delete(keyOf(send))
    over.set(keyOf(send), send.at)
    if (send.userId) channel?.postMessage({ over: keyOf(send), at: send.at, confirmed })
    // One this old is not sent by any tab.
    if (elsewhere && Date.now() - send.at <= FORGET_AFTER_MS) leaveTrace(send)
    else try { localStorage.removeItem(keyOf(send)) } catch { /* storage unavailable */ }
    otherCopy?.release(keyOf(send))
  }

  const store = (send: UnconfirmedSend): void => {
    mine.set(keyOf(send), send)
    over.delete(keyOf(send))
    inBox.delete(keyOf(send))
    persist(send)
  }
  const persist = (send: UnconfirmedSend): void => {
    if (!send.userId) return
    // A stopped one never goes out again, so its frame is not needed.
    const record = send.stopped ? { ...send, frame: { type: send.frame.type } } : send
    // In a full storage only what is not longer than before fits. Without
    // dedupeAtSend it is, and the send is then not repeated by itself.
    for (const shape of [record, { ...record, dedupeAtSend: undefined }]) {
      try { localStorage.setItem(keyOf(send), JSON.stringify(shape)); otherCopy?.release(keyOf(send)); return } catch { /* no room: kept in this page */ }
    }
    // An earlier write of it may still be there. Else the box must not lose its stored copy.
    try { if (localStorage.getItem(keyOf(send))) return } catch { /* storage unavailable */ }
    otherCopy?.hold(keyOf(send), send)
  }

  /** How long those handed over may still hold back the next, 0 when none does. */
  const answerDueIn = (userId: string | undefined, sessionId: string): number => Math.max(0, ...list(userId, sessionId).map((send) => {
    const at = handedOver.get(keyOf(send))
    return at === undefined ? 0 : at + ANSWER_WAIT_MS - performance.now()
  }))
  const next = (userId: string | undefined, sessionId: string): UnconfirmedSend | undefined =>
    toSend?.size ? list(userId, sessionId).find((send) => toSend?.has(keyOf(send))) : undefined

  return {
    /** Handed to the open connection; kept until the server answers for it. */
    keep(send: UnconfirmedSend): void {
      toReturn.delete(keyOf(send))
      firstHere.set(keyOf(send), send)
      store(send)
      handedOver.set(keyOf(send), performance.now())
    },
    /** Written while others wait: it goes out after them. */
    keepForLater(send: UnconfirmedSend): void {
      toReturn.delete(keyOf(send))
      send.unsent = true
      store(send)
      toSend ??= new Set()
      toSend.add(keyOf(send))
    },
    /** The person pressed Stop before the server confirmed it. */
    markStopped(send: UnconfirmedSend): void {
      send.stopped = true
      toReturn.add(keyOf(send))
      store(send)
    },
    /**
     * Answers other tabs that ask whether a send still waits here, and calls
     * `then` when one of ours may be given back. The result ends it.
     */
    listen(then: () => void): () => void {
      mayReturn = then
      const open = typeof BroadcastChannel === "undefined" ? null : new BroadcastChannel(TABS)
      channel = open
      if (open) open.onmessage = ({ data }: MessageEvent<{ ask?: string; waits?: string; over?: string; confirmed?: boolean; at?: number; handed?: string; dedupe?: boolean } | null>) => {
        // Only ids are said here, never what a message says.
        if (data?.over && typeof data.at === "number") {
          over.set(data.over, Math.max(data.at, over.get(data.over) ?? data.at))
          // Another tab confirmed the draft this tab still holds for lack of room.
          const local = mine.get(data.over)
          if (data.confirmed && local && local.at <= data.at) otherCopy?.release(data.over)
        }
        const handed = data?.handed ? mine.get(data.handed) : undefined
        if (handed) {
          delete handed.unsent
          if (data?.dedupe) handed.dedupeAtSend = true
        }
        if (data?.ask && (inBox.has(data.ask) || handedOver.has(data.ask) || (mine.has(data.ask) && toSend?.has(data.ask)))) open.postMessage({ waits: data.ask })
        const timer = data?.waits ? asking.get(data.waits) : undefined
        if (data?.waits && timer) { clearTimeout(timer); asking.delete(data.waits) }
      }
      return () => {
        open?.close()
        if (channel === open) channel = null
        for (const timer of asking.values()) clearTimeout(timer)
        asking.clear()
      }
    },
    /** Stopped elsewhere, or not to be repeated: not sent here, and given back only when no open tab still handles it. */
    leaveToOthers(send: UnconfirmedSend): void {
      const key = keyOf(send)
      toSend?.delete(key)
      if (asking.has(key)) return
      asking.set(key, setTimeout(() => {
        asking.delete(key)
        toReturn.add(key)
        toSend?.add(key)
        mayReturn()
      }, TAB_ANSWER_MS))
      channel?.postMessage({ ask: key })
    },
    /** Whether a stopped send is this page's to give back. */
    returnsHere: (send: UnconfirmedSend): boolean => toReturn.has(keyOf(send)),
    /**
     * Its words go back to the box. As when it is settled, a trace keeps
     * another tab that still holds a copy from sending it after all.
     */
    giveBack: forget,
    /** Its words are in the box of this page only, which could not be saved. */
    keepInBox(send: UnconfirmedSend): void {
      const key = keyOf(send)
      send.stopped = true
      mine.delete(key)
      toSend?.delete(key)
      toReturn.delete(key)
      handedOver.delete(key)
      over.set(key, send.at)
      inBox.add(key)
      persist(send)
    },
    isInBox: (send: UnconfirmedSend): boolean => inBox.has(keyOf(send)),
    /** Whether a new send has to wait for others. */
    othersWait: (userId: string | undefined, sessionId: string): boolean => answerDueIn(userId, sessionId) > 0 || next(userId, sessionId) !== undefined,
    answerDueIn,
    wasHandedOver: (send: UnconfirmedSend): boolean => handedOver.has(keyOf(send)),
    /** The chat is connected and may send: everything unconfirmed goes out, once per connection. */
    begin(userId: string | undefined, sessionId: string): void {
      if (begun) return
      begun = true
      toSend ??= new Set()
      for (const send of list(userId, sessionId)) if (!handedOver.has(keyOf(send))) toSend.add(keyOf(send))
    },
    next,
    forget,
    list,
    /** The server at the open connection recognises repeats, so also of what already went to it. */
    recognised(supported: boolean | null): void {
      // Another connection, maybe another server: it speaks only for what goes to it.
      if (supported === null) firstHere.clear()
      if (!supported) return
      for (const [key, send] of firstHere) {
        if (send.dedupeAtSend || !mine.has(key)) continue
        send.dedupeAtSend = true
        store(send)
      }
    },
    /** One that waited, or a repeat, was handed to the open connection. */
    handOver(send: UnconfirmedSend, recognised: boolean): void {
      if (send.unsent) {
        delete send.unsent
        if (recognised) send.dedupeAtSend = true
        firstHere.set(keyOf(send), send)
        persist(send)
        // The page that wrote it has its own copy, and the write may have failed.
        if (send.userId) channel?.postMessage({ handed: keyOf(send), dedupe: recognised })
      }
      handedOver.set(keyOf(send), performance.now())
      toSend?.delete(keyOf(send))
    },
    /** The connection ended or the chat was left: what is unconfirmed may go out once more. */
    connectionEnded(): void {
      handedOver.clear()
      firstHere.clear()
      toSend = null
      begun = false
    },
    /**
     * Removes this person's sends the server no longer remembers. Nothing else
     * would when their chat is never opened again (deleted, access taken away).
     * Those of this page and of the chat being opened stay: that chat puts its
     * own back in the box.
     */
    prune(userId: string | undefined, openSessionId: string): void {
      if (!userId) return
      try {
        const prefix = PREFIX + JSON.stringify([userId]).slice(0, -1) + ","
        const keys = Array.from({ length: localStorage.length }, (_, i) => localStorage.key(i))
        for (const key of keys) {
          const send = key?.startsWith(prefix) && !mine.has(key) ? parse(localStorage.getItem(key)) : null
          if (key && send && (send.returned || send.sessionId !== openSessionId) && Date.now() - send.at > FORGET_AFTER_MS) localStorage.removeItem(key)
        }
      } catch { /* storage unavailable */ }
    },
    /** Written on this page, so its text is still on screen here. */
    isMine: (send: UnconfirmedSend): boolean => mine.has(keyOf(send)),
    /** The server answered for the send with this receipt or id. */
    settle(userId: string | undefined, sessionId: string, ids: readonly (string | undefined)[]): void {
      for (const send of list(userId, sessionId)) if (answers(send, ids)) forget(send, true)
    },
  }
}

export type UnconfirmedSends = ReturnType<typeof createUnconfirmedSends>
