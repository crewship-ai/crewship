import { randomUUIDv4 } from "@/lib/random-id"
import type { FormBlock, FormField } from "./check"
import { answer, writtenIn, type FormProblem } from "./form"
import { WORDS, type AppLanguage } from "./language"

/*
 * A form that keeps one set of answers for each person ("answers": true). What
 * is typed is saved by itself as a draft that only its writer sees, and sent
 * when they say so. All of it lives outside React, so another screen, new data
 * or a lost connection takes nothing away.
 */

export interface SavedAnswers {
  revision: number
  draft: Record<string, unknown> | null
  sent: { sent_at: string; values: Record<string, unknown> } | null
}
export type AnswersRefusal = "answers" | "empty" | "long" | "release" | "stale" | "closed" | "gone" | "wait" | "offline" | "server"
export type AnswersReply = { ok: true; saved: SavedAnswers } | { ok: false; reason: AnswersRefusal; problems?: FormProblem[] }

/** How the answers of one person reach the server. */
export interface AnswersPort {
  load: (form: string) => Promise<AnswersReply>
  /** `leaving`: the page may be gone before there is a reply. */
  save: (form: string, revision: number, values: Record<string, unknown>, leaving: boolean) => Promise<AnswersReply>
  send: (form: string, revision: number, values: Record<string, unknown>, key: string) => Promise<AnswersReply>
  /** The App has another release: reads it, so the form gets its new questions. */
  reload: () => Promise<void>
}

export interface AnswersView {
  at: "loading" | "failed" | "ready"
  values: Readonly<Record<string, string>>
  busy: "" | "saving" | "sending"
  /** What came of the last save or send. */
  said: "" | "saved" | "sent" | Exclude<AnswersRefusal, "stale" | "gone">
  problems: readonly FormProblem[]
  closed: boolean
  /** Shown to the owner as a client would see it; nothing can be written. */
  preview: boolean
  /** Something was sent before, and differs from what is written now. */
  wasSent: boolean
  unsent: boolean
  /** Not on the server yet. */
  unsaved: boolean
  /** Another device saved different answers; the person chooses. */
  conflict: boolean
}

const PAUSE = 1500, APART = 5000, RETRY = 10_000, WAIT = 60_000

/** An answer of the server as it is typed into its field. */
function writtenOf(field: FormField, value: unknown, lang: AppLanguage): string {
  if (typeof value === "boolean") return value ? "yes" : "no"
  if (typeof value === "number") return lang === "cs" ? String(value).replace(".", ",") : String(value)
  return typeof value === "string" ? value : ""
}

export class AnswersForm {
  private view: AnswersView = { at: "loading", values: {}, busy: "", said: "", problems: [], closed: false, preview: false, wasSent: false, unsent: false, unsaved: false, conflict: false }
  private readonly listeners = new Set<() => void>()
  private revision = 0
  /** What the server has, in the form of `texts`. */
  private saved = ""
  private sent: string | null = null
  private theirs: SavedAnswers | null = null
  private key: { key: string; texts: string } | null = null
  private running: Promise<void> | null = null
  private started = 0
  private timer: ReturnType<typeof setTimeout> | undefined
  private over = false
  /** A send that did not get through is tried again as a send, with the same key. */
  private resend = false

  constructor(private block: FormBlock, private readonly lang: AppLanguage, private readonly port: AnswersPort, closed: boolean | "preview") {
    this.saved = this.texts({})
    this.view = { ...this.view, closed: closed !== false, preview: closed === "preview" }
  }

  subscribe = (listener: () => void) => { this.listeners.add(listener); return () => { this.listeners.delete(listener) } }
  read = () => this.view

  /** The same form in the release on screen now. */
  follow(block: FormBlock, closed: boolean) {
    if (block === this.block && closed === this.view.closed) return
    this.block = block
    this.show({ closed })
  }

  /** Nothing is saved any more: the link has ended or the person signed out. */
  stop() { this.over = true; clearTimeout(this.timer) }

  /** What the person wrote and has not sent, in the order of the questions. */
  unsentAnswers(): string[] {
    return this.view.unsent ? this.block.fields.map(field => {
      const text = writtenIn(this.draft(), field).trim()
      return text && field.kind === "yes_no" ? WORDS[this.lang][text === "yes" ? "yes" : "no"] : text
    }).filter(Boolean) : []
  }

  start() { if (this.view.at === "loading" && !this.running) void this.run("", () => this.load()) }
  retry() {
    if (this.view.at === "failed") { this.show({ at: "loading" }); this.start() } else void (this.resend ? this.send() : this.save())
  }

  write(name: string, value: string) {
    if (this.view.at !== "ready" || this.view.closed || this.view.conflict) return
    this.resend = false
    this.show({ values: { ...this.view.values, [name]: value }, said: "", problems: this.view.problems.filter(problem => problem.field !== name) })
    this.schedule(PAUSE)
  }

  /** Saves what is not saved. Resolves to whether everything is. */
  async save(leaving = false): Promise<boolean> {
    if (this.running && leaving) return false
    while (this.running) await this.running
    if (this.can() && this.view.unsaved) {
      const texts = this.texts(), values = this.answers()
      await this.run("saving", async () => {
        const reply = await this.port.save(this.block.id, this.revision, values, leaving)
        if (!reply.ok) return this.refused(reply, texts)
        this.revision = reply.saved.revision
        this.saved = texts
        this.show({ said: this.texts() !== texts ? "" : this.view.said === "release" ? "release" : "saved", problems: [] })
      })
    }
    return !this.view.unsaved
  }

  async send(half: readonly string[] = []) {
    if (this.view.busy === "sending" || !this.can()) return
    clearTimeout(this.timer)
    if (half.length) return this.show({ said: "answers", problems: half.map(field => ({ field, code: "date" })) })
    while (this.running) await this.running
    if (!this.can()) return
    this.resend = false
    const texts = this.texts(), values = this.answers()
    // The same answers sent again are the same sending, should the first reply have been lost.
    if (this.key?.texts !== texts) this.key = { key: randomUUIDv4(), texts }
    const { key } = this.key
    await this.run("sending", async () => {
      const reply = await this.port.send(this.block.id, this.revision, values, key)
      if (!reply.ok) {
        this.resend = this.texts() === texts && ["offline", "server", "wait"].includes(reply.reason)
        return this.refused(reply, texts)
      }
      this.arrived(reply.saved.revision, texts)
    })
  }

  /** Ends a conflict: with the answers of the other device, or with those typed here. */
  choose(which: "theirs" | "mine") {
    const { theirs } = this
    if (!theirs) return
    this.theirs = null
    if (which === "theirs") this.adopt(theirs)
    else {
      this.know(theirs)
      this.show({ conflict: false })
      void this.save()
    }
  }

  private can() { return !this.over && this.view.at === "ready" && !this.view.closed && !this.view.conflict }
  private draft() { return { key: "", values: this.view.values } }
  private answers(): Record<string, unknown> {
    return Object.fromEntries(this.block.fields.map(field => [field.name, answer(field, writtenIn(this.draft(), field), this.lang)] as const).filter(([, value]) => value !== undefined))
  }
  /** For comparing: only the questions of this form, without spaces around an answer. */
  private texts(values = this.view.values) {
    return JSON.stringify(this.block.fields.map(field => writtenIn({ key: "", values }, field).trim().replace(/\r\n?/g, "\n")))
  }
  private written(values: Record<string, unknown>) {
    return Object.fromEntries(this.block.fields.map(field => [field.name, Object.hasOwn(values, field.name) ? writtenOf(field, values[field.name], this.lang) : ""]))
  }

  private show(change: Partial<AnswersView>) {
    const next = { ...this.view, ...change }, texts = this.texts(next.values)
    this.view = { ...next, wasSent: this.sent !== null, unsaved: next.at === "ready" && texts !== this.saved, unsent: next.at === "ready" && texts !== (this.sent ?? this.texts({})) }
    for (const listener of this.listeners) listener()
  }

  private know(saved: SavedAnswers) {
    this.revision = saved.revision
    this.sent = saved.sent && this.texts(this.written(saved.sent.values))
    this.saved = this.texts(this.written(saved.draft ?? saved.sent?.values ?? {}))
  }
  private adopt(saved: SavedAnswers) {
    this.know(saved)
    this.show({ at: "ready", values: this.written(saved.draft ?? saved.sent?.values ?? {}), said: "", problems: [], conflict: false })
  }
  private arrived(revision: number, texts: string) {
    this.revision = revision
    this.saved = this.sent = texts
    this.key = null
    this.resend = false
    this.show({ said: this.texts() === texts ? "sent" : "", problems: [] })
  }

  private async load() {
    const reply = await this.port.load(this.block.id)
    if (reply.ok) this.adopt(reply.saved); else this.show({ at: "failed" })
  }

  private async refused(reply: Extract<AnswersReply, { ok: false }>, tried: string): Promise<void> {
    switch (reply.reason) {
      case "gone": return
      case "closed": return this.show({ closed: true, said: "closed" })
      case "stale": return this.compare(tried)
      case "release":
        this.show({ said: "release" })
        await this.port.reload()
        return this.schedule(PAUSE)
      default:
        this.show({ said: reply.reason, problems: reply.problems ?? [] })
        if (reply.reason === "offline" || reply.reason === "server") this.schedule(RETRY)
        if (reply.reason === "wait") this.schedule(WAIT)
    }
  }

  /**
   * The server has a newer revision. It is this page's own when the reply to a
   * save was lost; only different answers are a conflict.
   */
  private async compare(tried: string) {
    const reply = await this.port.load(this.block.id)
    if (!reply.ok) return reply.reason === "stale" ? undefined : this.refused(reply, tried)
    const before = this.saved
    const { draft, sent } = reply.saved
    const now = this.texts(this.written(draft ?? sent?.values ?? {}))
    if (now === tried || now === before) {
      const sentNow = !draft && sent !== null && this.key?.texts === now
      this.know(reply.saved)
      if (sentNow) return this.arrived(reply.saved.revision, now)
      this.show({ said: this.texts() === now ? "saved" : "" })
      return this.schedule(PAUSE)
    }
    this.theirs = reply.saved
    this.show({ conflict: true, said: "" })
  }

  private schedule(after: number) {
    clearTimeout(this.timer)
    if (this.can() && (this.view.unsaved || this.resend)) this.timer = setTimeout(() => void (this.resend ? this.send() : this.save()), Math.max(after, this.started + APART - Date.now()))
  }

  private async run(busy: AnswersView["busy"], work: () => Promise<void>) {
    clearTimeout(this.timer)
    if (busy) { this.started = Date.now(); this.show({ busy }) }
    const mine = work().finally(() => {
      this.running = null
      if (busy) this.show({ busy: "" })
      // Typed while this was on its way.
      if (this.view.unsaved && (this.view.said === "" || this.view.said === "saved" || this.view.said === "sent")) this.schedule(PAUSE)
    })
    this.running = mine
    await mine
  }
}
