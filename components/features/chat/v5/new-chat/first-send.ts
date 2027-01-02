/**
 * The first send of a new chat (PRD N5, N5a, N5b · B10).
 *
 * Nothing exists on the server until the person sends. The files they picked
 * stay in the browser as `File`s until then. Send does, in one step:
 *
 *   1. store each file on a new chat (`send: false`, one file per request) —
 *      the first request creates the chat;
 *   2. import a workbook into a Sheet tied to that chat, when the page offers it;
 *   3. send the message, naming the stored files the way every chat message does.
 *
 * Every request carries the same client key, so a double click, a retry after
 * a timeout or a retry after a failed step resumes the same chat and never
 * makes a second chat or a second message. The key is kept until the send
 * succeeds; a failure leaves the person's text and files where they were (the
 * caller keeps them) and the next Send resumes.
 */

import { composeMessageWithAttachments } from "@/lib/attachment-message"
import { ChatStartError, fileNotAttached, newChatStartKey, startAgentChat, type ChatStartAttachment, type ChatStartResult } from "@/lib/chat-v5-api"
import { isWorkbookName } from "@/components/features/chat/artifact-context/sheet/workbook-file"

export interface FirstSendResult {
  chatId: string
  messageId: string
  /** Saved, but the agent was busy: the chat shows "Send again". */
  notRun: boolean
  /** Not saved yet: the agent was busy and the message waits in the chat's queue as this item. The chat shows it there. */
  queuedItemId?: string
  /** Sheets made from workbooks picked before the first message. */
  sheetPageIds: string[]
  /** An earlier try with other words may be the message the server has: check before dropping these. */
  mayHoldEarlierText?: boolean
}

/** A send that may have reached the server; the same key continues it after a reload. */
export interface FirstSendAttempt {
  key: string
  agentId: string
  /** The message as it was first asked to be sent, or null when only files were. */
  text: string | null
}

/** Makes a Sheet from a workbook, tied to the chat from version 1. Returns the Sheet's page id. */
export type WorkbookImporter = (chatId: string, file: File, signal?: AbortSignal) => Promise<string>

export interface FirstSendInput {
  workspaceId: string
  agentId: string
  text: string
  files: File[]
  importWorkbook?: WorkbookImporter | null
  signal?: AbortSignal
}

type StartFn = typeof startAgentChat

const fileKey = (f: File) => `${f.name}\u0000${f.size}\u0000${f.lastModified}`

/** How long to wait before asking again when the server is still saving. */
const RESEND_DELAYS_MS = [800, 1500, 3000, 5000]

/**
 * One first send, resumable. Create one per new-chat draft; reset it when the
 * recipient changes (a key belongs to one agent).
 */
export class FirstSend {
  private key: string | null = null
  private agentId: string | null = null
  private chatId: string | null = null
  private asked: string | null = null
  private resumed = false
  private stored = new Map<string, ChatStartAttachment>()
  private sheets = new Map<string, string>()
  private inflight: Promise<FirstSendResult> | null = null
  private done: FirstSendResult | null = null

  constructor(private readonly start: StartFn = startAgentChat, private readonly sleep: (ms: number) => Promise<void> = (ms) => new Promise((r) => setTimeout(r, ms))) {}

  /** The key the next request will carry (null before the first Send). */
  get requestKey(): string | null { return this.key }
  get pending(): boolean { return this.inflight !== null }
  /** The chat a failed send already created, if any. */
  get createdChatId(): string | null { return this.chatId }

  /** The send to continue after a reload, once one was tried. */
  get attempt(): FirstSendAttempt | null { return this.key && this.agentId && !this.done ? { key: this.key, agentId: this.agentId, text: this.asked } : null }
  /** Continue a send another page of this tab tried. */
  resume(attempt: FirstSendAttempt): void {
    if (this.key) return
    this.key = attempt.key
    this.agentId = attempt.agentId
    this.asked = attempt.text
    this.resumed = true
  }

  /** Forget everything: a new recipient, or the draft was sent and cleared. */
  reset(): void {
    if (this.inflight) return
    this.key = null
    this.agentId = null
    this.chatId = null
    this.asked = null
    this.resumed = false
    this.stored.clear()
    this.sheets.clear()
    this.done = null
  }

  /** Takes the key the next send will carry, so that it can be stored before anything goes out. */
  prepare(agentId: string): void {
    if (this.done || this.inflight) return
    if (this.agentId && this.agentId !== agentId) this.reset()
    this.agentId = agentId
    this.key ??= newChatStartKey()
  }

  /** Send, or join the send already running. A second call while one runs returns the same promise. */
  send(input: FirstSendInput): Promise<FirstSendResult> {
    if (this.done) return Promise.resolve(this.done)
    if (this.inflight) return this.inflight
    this.prepare(input.agentId)
    this.inflight = this.run(input).then(
      (result) => { this.done = result; this.inflight = null; return result },
      (error) => { this.inflight = null; throw error },
    )
    return this.inflight
  }

  private async run(input: FirstSendInput): Promise<FirstSendResult> {
    const key = this.key!
    const remember = (r: ChatStartResult) => { if (r.chat_id) this.chatId = r.chat_id }
    try {
      for (const file of input.files) {
        const id = fileKey(file)
        if (this.stored.has(id)) continue
        const res = await this.start({ workspaceId: input.workspaceId, agentId: input.agentId, clientRequestId: key, send: false, files: [file], signal: input.signal })
        remember(res)
        const att = res.attachments[0]
        // No confirmed file, no message: it would go out without it and look sent.
        if (!att?.path) throw fileNotAttached(file.name, "unknown", 502, this.chatId)
        this.stored.set(id, att)
      }
      // The first workbook opens as a Sheet; any other stays an attachment the agent can read.
      const workbook = input.files.find((f) => isWorkbookName(f.name))
      if (input.importWorkbook && this.chatId && workbook && !this.sheets.has(fileKey(workbook))) {
        this.sheets.set(fileKey(workbook), await input.importWorkbook(this.chatId, workbook, input.signal))
      }
      const attachments = input.files.map((f) => this.stored.get(fileKey(f))).filter((a): a is ChatStartAttachment => !!a)
      const content = composeMessageWithAttachments(input.text, attachments.map((a) => ({ name: a.filename, path: a.path, status: "ready" as const })))
      // The key sends one message. If an earlier try did arrive, the server answers that one, whatever is asked now.
      const mayHoldEarlierText = this.asked === null ? this.resumed : this.asked !== content
      this.asked ??= content
      const checked = mayHoldEarlierText ? { mayHoldEarlierText } : {}
      let res: ChatStartResult | null = null
      for (let attempt = 0; ; attempt++) {
        try {
          res = await this.start({ workspaceId: input.workspaceId, agentId: input.agentId, clientRequestId: key, send: true, content, signal: input.signal })
          remember(res)
          if (res.state !== "sending") break
        } catch (error) {
          if (error instanceof ChatStartError && error.chatId) this.chatId = error.chatId
          if (!(error instanceof ChatStartError && error.code === "in_progress")) throw error
        }
        // Still being saved: ask again with the same key; it cannot send twice.
        if (attempt >= RESEND_DELAYS_MS.length) throw new ChatStartError("The message is taking longer than usual to send. Try again.", 202, "in_progress", this.chatId)
        await this.sleep(RESEND_DELAYS_MS[attempt])
      }
      if (res?.state === "queued" && res.item_id) return { chatId: res.chat_id, messageId: "", notRun: false, queuedItemId: res.item_id, sheetPageIds: [...this.sheets.values()], ...checked }
      if (!res?.message_id) throw new ChatStartError("The message was not sent. Try again.", 502, "not_sent", this.chatId)
      return { chatId: res.chat_id, messageId: res.message_id, notRun: res.state === "not_run", sheetPageIds: [...this.sheets.values()], ...checked }
    } catch (error) {
      if (error instanceof ChatStartError && error.chatId) this.chatId = error.chatId
      throw error
    }
  }
}

/** The sentence the composer shows under a failed send. Text and files stay. */
export function firstSendFailure(error: unknown): string {
  if (error instanceof ChatStartError) {
    if (error.code === "restricted_member") return "You can't start this kind of chat here. Ask a workspace admin for chat access."
    return error.message
  }
  if (error instanceof Error && error.name === "AbortError") return "Sending was cancelled. Your message is still here."
  return "The message was not sent. Try again."
}
