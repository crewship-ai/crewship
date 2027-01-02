import { AnswersForm, type AnswersPort, type AnswersRefusal, type AnswersReply, type SavedAnswers } from "@/lib/pages/app-kit/answers"
import { checkApp, type App, type AppBlock, type AppCheck, type FormBlock } from "@/lib/pages/app-kit/check"
import type { AppData } from "@/components/features/app-kit/context"
import { readAnswers, readApp, readData, saveAnswers, sendAnswers, type Answer, type ClientAppInfo } from "./api"

import { clientCollections, photoAddresses } from "./collections"
import { ClientThread } from "./thread"

/*
 * One open link: the App, its live data and the answers of the client. It
 * lives outside React, so what the client typed outlasts everything the page
 * draws. When the link ends, everything of the App is dropped and only the
 * client's own unsent answers are handed over.
 */

export interface SessionView { info: ClientAppInfo; check: AppCheck; data: AppData; /** Where the photos beside the rows are, by digest. */ photos: ReadonlyMap<string, string>; lost: boolean; /** Unsent answers to forms and questions the App no longer has. */ left: readonly string[] }

const EVERY = 30_000
/** Anyone may have a public link open: many ask, so less often, and not all at the same moment. */
const EVERY_PUBLIC = 120_000
const spread = () => EVERY_PUBLIC * (0.75 + Math.random() / 2)

function formsIn(blocks: readonly AppBlock[]): FormBlock[] {
  return blocks.flatMap(block => {
    if (block.type === "form") return [block]
    if (block.type === "section") return formsIn(block.blocks)
    if (block.type === "columns") return block.columns.flatMap(column => formsIn(column.blocks))
    return block.type === "tabs" ? block.tabs.flatMap(tab => formsIn(tab.blocks)) : []
  })
}
export const answerForms = (app: App): FormBlock[] => app.screens.flatMap(screen => formsIn(screen.blocks)).filter(form => form.answers)

function refusalOf({ status, code, problems }: Extract<Answer<unknown>, { ok: false }>): AnswersRefusal {
  if (status === 0) return "offline"
  if (code === "client_answers_changed") return "stale"
  if (code === "client_answers_closed") return "closed"
  if (code === "client_release_changed" || code === "client_not_found") return "release"
  if (status === 404) return "gone"
  if (status === 429) return "wait"
  if (status === 413) return "long"
  if (code === "form_invalid") return problems?.some(problem => problem.code !== "empty") ? "answers" : "empty"
  return "server"
}

export class ClientSession {
  private view: SessionView
  readonly thread: ClientThread
  private readonly listeners = new Set<() => void>()
  private readonly forms = new Map<string, AnswersForm>()
  private readonly gone = new Set<AnswersForm>()
  private timer: ReturnType<typeof setTimeout> | undefined
  private reading = false
  private over = false

  constructor(readonly id: string, info: ClientAppInfo, private readonly onEnd: (kept: string[]) => void) {
    this.view = { info, check: checkApp(info.files), data: { state: "loading" }, photos: new Map(), lost: false, left: [] }
    this.thread = new ClientThread(id, () => this.end())
  }

  /** Opened by a public link: there is nobody to answer or to write to. */
  isPublic = () => this.view.info.viewer.kind === "public"
  private every = () => this.isPublic() ? spread() : EVERY

  subscribe = (listener: () => void) => { this.listeners.add(listener); return () => { this.listeners.delete(listener) } }
  read = () => this.view

  /** Reads the data now and then again and again, while somebody can see the page. */
  start(): () => void {
    const seen = () => {
      if (document.visibilityState === "hidden") { clearTimeout(this.timer); return void this.save(true) }
      // The link may have ended while nobody looked.
      void this.refresh()
    }
    // Back to a page the browser kept as it was.
    const shown = (event: PageTransitionEvent) => { if (event.persisted) seen() }
    const back = () => { void this.refresh(); for (const form of this.forms.values()) form.retry() }
    const away = () => void this.save(true)
    const leave = (event: BeforeUnloadEvent) => { if (this.unsaved()) event.preventDefault() }
    document.addEventListener("visibilitychange", seen)
    window.addEventListener("pageshow", shown)
    window.addEventListener("online", back)
    window.addEventListener("pagehide", away)
    window.addEventListener("beforeunload", leave)
    void this.refresh()
    return () => {
      clearTimeout(this.timer)
      document.removeEventListener("visibilitychange", seen)
      window.removeEventListener("pageshow", shown)
      window.removeEventListener("online", back)
      window.removeEventListener("pagehide", away)
      window.removeEventListener("beforeunload", leave)
    }
  }

  /** The answers of one form. The same object for as long as the link is open. */
  form = (block: FormBlock): AnswersForm => {
    let form = this.forms.get(block.id)
    if (!form) {
      form = new AnswersForm(block, this.view.check.app?.lang ?? "en", this.port, !this.view.info.viewer.can_answer)
      this.forms.set(block.id, form)
      form.subscribe(() => {
        const left = this.left()
        if (!this.over && left.join("\n\n") !== this.view.left.join("\n\n")) this.show({ left })
      })
    }
    return form
  }

  unsaved() { return Boolean(this.thread.read().text.trim()) || [...this.forms.values()].some(form => form.read().unsaved) }
  async save(leaving = false): Promise<boolean> {
    return (await Promise.all([...this.forms.values()].map(form => form.save(leaving)))).every(Boolean) && !this.thread.read().text.trim()
  }

  /** Nothing more is read or saved. */
  stop() {
    this.over = true
    this.thread.stop()
    clearTimeout(this.timer)
    for (const form of this.forms.values()) form.stop()
  }

  /** The server does not know this link any more. */
  end() {
    if (this.over) return
    const kept = this.unsent([...this.forms.values(), ...this.gone]).concat(this.thread.read().text.trim() || [])
    this.stop()
    this.onEnd(kept)
  }

  refresh = async (): Promise<void> => {
    clearTimeout(this.timer)
    if (this.over || this.reading) return
    this.reading = true
    if (!this.isPublic()) void this.thread.refresh()
    const answer = await readData(this.id)
    this.reading = false
    if (this.over) return
    if (answer.ok) {
      // New rows are never drawn in an App they were not approved for.
      if (answer.body.release !== this.view.info.release && !await this.reload(answer.body.release)) return this.wait()
      this.show({ data: { state: "ready", collections: clientCollections(answer.body) }, photos: photoAddresses(answer.body), lost: false })
    } else if (answer.status === 404) return this.end()
    else this.show({ lost: true, data: this.view.data.state === "loading" ? { state: "unavailable" } : this.view.data })
    this.wait()
  }

  /** Reads the App again. Resolves to whether it is now the release asked for. */
  private async reload(release?: number): Promise<boolean> {
    const answer = await readApp(this.id)
    if (this.over) return false
    if (!answer.ok) { if (answer.status === 404) this.end(); return false }
    const info = answer.body, changed = info.release !== this.view.info.release
    const check = changed ? checkApp(info.files) : this.view.check
    const now = new Map((check.app ? answerForms(check.app) : []).filter(form => info.forms.includes(form.id)).map(form => [form.id, form]))
    for (const [id, form] of this.forms) {
      const block = now.get(id)
      if (block) form.follow(block, !info.viewer.can_answer)
      else { form.stop(); this.forms.delete(id); this.gone.add(form) }
    }
    // The old rows go with the old App.
    this.show({ info, check, left: this.left(), ...(changed && { data: { state: "loading" } }) })
    if (changed && release === undefined) void this.refresh()
    return release === undefined || info.release === release
  }

  private unsent(forms: AnswersForm[]) { return forms.flatMap(form => form.unsentAnswers()) }
  private left() { return this.unsent([...this.gone]).concat([...this.forms.values()].flatMap(form => form.leftover())) }
  private wait() {
    clearTimeout(this.timer)
    if (!this.over && document.visibilityState !== "hidden") this.timer = setTimeout(() => void this.refresh(), this.every())
  }
  private show(change: Partial<SessionView>) {
    this.view = { ...this.view, ...change }
    for (const listener of this.listeners) listener()
  }

  private reply(answer: Answer<SavedAnswers>): AnswersReply {
    if (answer.ok) return { ok: true, saved: answer.body }
    const reason = refusalOf(answer)
    if (reason === "gone") this.end()
    return { ok: false, reason, problems: answer.problems }
  }
  private readonly port: AnswersPort = {
    load: async form => this.reply(await readAnswers(this.id, form)),
    save: async (form, revision, values, leaving) => this.reply(await saveAnswers(this.id, form, { release: this.view.info.release, revision, values }, leaving)),
    send: async (form, revision, values, key) => this.reply(await sendAnswers(this.id, form, { release: this.view.info.release, revision, key, values })),
    reload: async () => { await this.reload() },
  }
}
