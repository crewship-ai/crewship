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
function writtenOf(value: unknown, lang: AppLanguage): string {
  if (typeof value === "boolean") return value ? "yes" : "no"
  if (typeof value === "number") return lang === "cs" ? String(value).replace(".", ",") : String(value)
  return typeof value === "string" ? value : ""
}

/** Whether an answer typed into a field of the kind `from` can be shown in this one. */
function fits(from: FormField["kind"], field: FormField, text: string): boolean {
  if (from === "yes_no" || field.kind === "yes_no") return from === field.kind
  if (field.kind === "date") return /^\d{4}-\d{2}-\d{2}$/.test(text)
  return writtenIn({ key: "", values: { [field.name]: text } }, field) !== ""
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
  /** Unsent answers whose question or option the form no longer has, by the name of their field. */
  private readonly homeless = new Map<string, string>()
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
    const values = { ...this.view.values }
    const sent = this.sent === null ? [] : JSON.parse(this.sent) as string[]
    this.block.fields.forEach((field, index) => {
      const text = writtenIn(this.draft(), field).trim(), now = block.fields.find(({ name }) => name === field.name)
      if (!text || text === sent[index] || now && fits(field.kind, now, text)) return
      this.homeless.set(field.name, this.asRead(field.kind, text))
      if (now && now.kind !== field.kind) values[field.name] = ""
    })
    // A question that came back has its answer again.
    for (const field of block.fields) {
      const text = writtenIn({ key: "", values }, field).trim()
      if (text && this.homeless.get(field.name) === this.asRead(field.kind, text)) this.homeless.delete(field.name)
    }
    this.block = block
    this.show({ closed, values })
  }

  /** Nothing is saved any more: the link has ended or the person signed out. */
  stop() { this.over = true; clearTimeout(this.timer) }

  /** What the person wrote, did not send, and has no place in the form any more. */
  leftover(): string[] { return [...this.homeless.values()] }

  /** What the person wrote and has not sent, in the order of the questions. */
  unsentAnswers(): string[] {
    return this.leftover().concat(this.view.unsent ? this.block.fields.map(field => this.asRead(field.kind, writtenIn(this.draft(), field).trim())).filter(Boolean) : [])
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
  private asRead(kind: FormField["kind"], text: string) { return text && kind === "yes_no" ? WORDS[this.lang][text === "yes" ? "yes" : "no"] : text }
  private draft() { return { key: "", values: this.view.values } }
  private answers(): Record<string, unknown> {
    return Object.fromEntries(this.block.fields.map(field => [field.name, answer(field, writtenIn(this.draft(), field), this.lang)] as const).filter(([, value]) => value !== undefined))
  }
  /** For comparing: only the questions of this form, without spaces around an answer. */
  private texts(values = this.view.values) {
    return JSON.stringify(this.block.fields.map(field => writtenIn({ key: "", values }, field).trim().replace(/\r\n?/g, "\n")))
  }
  private written(values: Record<string, unknown>) {
    return Object.fromEntries(this.block.fields.map(field => {
      const value = Object.hasOwn(values, field.name) ? values[field.name] : "", text = writtenOf(value, this.lang)
      return [field.name, fits(typeof value === "boolean" ? "yes_no" : "text", field, text) ? text : ""]
    }))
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
    // A draft from before the form changed may answer what is not asked any more.
    for (const [name, value] of Object.entries(saved.draft ?? {})) {
      const kind = typeof value === "boolean" ? "yes_no" : "text", text = writtenOf(value, this.lang).trim(), field = this.block.fields.find(item => item.name === name)
      if (text && value !== saved.sent?.values[name] && !(field && fits(kind, field, text))) this.homeless.set(name, this.asRead(kind, text))
    }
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
