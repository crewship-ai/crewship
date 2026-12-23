import { randomUUIDv4 } from "@/lib/random-id"
import { readMessages, sendMessage, type ClientMessage } from "./api"

export const MESSAGE_LENGTH = 2000

export interface ThreadView {
  /** null until they were read once. */
  messages: readonly ClientMessage[] | null
  text: string
  busy: boolean
  said: "" | "offline" | "failed" | "wait" | "full" | "long" | "unread"
  /** Messages of the team nobody has looked at on this page. */
  unseen: number
}

/** The messages between one client and the team. What is being written outlasts closing the window with them. */
export class ClientThread {
  private view: ThreadView = { messages: null, text: "", busy: false, said: "", unseen: 0 }
  private readonly listeners = new Set<() => void>()
  private readonly seen = new Set<string>()
  private key: { key: string; body: string } | null = null
  private reads = 0
  private open = false
  private over = false
  constructor(private readonly id: string, private readonly onGone: () => void) {}

  subscribe = (listener: () => void) => { this.listeners.add(listener); return () => { this.listeners.delete(listener) } }
  read = () => this.view
  stop() { this.over = true }

  refresh = async (): Promise<void> => {
    if (this.over) return
    const mine = ++this.reads
    const answer = await readMessages(this.id)
    if (this.over || mine !== this.reads) return
    if (!answer.ok) {
      if (answer.status === 404) this.onGone()
      else if (!this.view.messages) this.show({ said: "unread" })
      return
    }
    const { messages } = answer.body
    // The server does not keep what was read. What the client answered, they have read.
    if (!this.view.messages) for (const message of messages.slice(0, messages.findLastIndex(item => item.author_kind === "client") + 1)) this.seen.add(message.id)
    this.show({ messages, said: this.view.said === "unread" ? "" : this.view.said })
  }

  look(open: boolean) { this.open = open; this.show({}); if (open) void this.refresh() }
  write(text: string) { this.show({ text, said: "" }) }

  async send() {
    const body = this.view.text.trim()
    if (!body || this.view.busy || this.over) return
    if ([...body].length > MESSAGE_LENGTH) return this.show({ said: "long" })
    // The same text sent again is the same message, should the first reply have been lost.
    if (this.key?.body !== body) this.key = { key: randomUUIDv4(), body }
    this.show({ busy: true, said: "" })
    const answer = await sendMessage(this.id, this.key.key, body)
    if (this.over) return
    if (answer.ok) {
      this.key = null
      this.show({ text: this.view.text.trim() === body ? "" : this.view.text })
      await this.refresh()
      return this.show({ busy: false })
    }
    if (answer.status === 404) return this.onGone()
    this.show({ busy: false, said: answer.status === 0 ? "offline" : answer.status === 429 ? "wait" : answer.code === "client_messages_full" ? "full" : answer.code === "form_invalid" || answer.status === 413 ? "long" : "failed" })
  }

  private show(change: Partial<ThreadView>) {
    const next = { ...this.view, ...change }
    if (this.open) for (const message of next.messages ?? []) this.seen.add(message.id)
    this.view = { ...next, unseen: next.messages?.filter(message => message.author_kind === "member" && !this.seen.has(message.id)).length ?? 0 }
    for (const listener of this.listeners) listener()
  }
}
