"use client"

import { useEffect, useRef, useSyncExternalStore, type FormEvent } from "react"
import type { AnswersForm } from "@/lib/pages/app-kit/answers"
import type { FormBlock } from "@/lib/pages/app-kit/check"
import { writtenIn } from "@/lib/pages/app-kit/form"
import { useAppKit } from "./context"
import { Question, saysOf } from "./form-question"

/** The person's own answers: saved while they write, and sent when they say so. */
export function AnswersFields({ block, id, form }: { block: FormBlock; id: string; form: AnswersForm }) {
  const { words: all } = useAppKit()
  const words = all.form.own
  const view = useSyncExternalStore(form.subscribe, form.read, form.read)
  const fields = useRef<HTMLFormElement>(null)
  const asked = useRef(false)
  useEffect(() => { form.start() }, [form])
  // Only after Send: a save by itself must not move anybody away from the field they write in.
  useEffect(() => {
    if (view.busy || !asked.current) return
    asked.current = false
    const first = block.fields.findIndex(field => view.problems.some(problem => problem.field === field.name))
    if (first >= 0) fields.current?.querySelector<HTMLElement>(`[data-app-field="${first}"] :is(input, select, textarea)`)?.focus()
  }, [view, block])

  if (view.at === "loading") return <div className="app-wait" aria-busy="true"><span className="sr-only">{all.loading}</span></div>
  if (view.at === "failed") return <div className="app-form-end"><p role="alert">{words.unread}</p><button type="button" className="app-button" onClick={() => form.retry()}>{words.again}</button></div>

  const send = (event: FormEvent) => {
    event.preventDefault()
    asked.current = true
    // A date that is only half written has no value, only this flag.
    void form.send(block.fields.filter((field, index) => field.kind === "date" && fields.current?.querySelector<HTMLInputElement>(`[data-app-field="${index}"] input`)?.validity.badInput).map(field => field.name))
  }
  const failed = view.said !== "" && view.said !== "saved" && view.said !== "sent" && view.said !== "closed" ? view.said : null
  const locked = view.closed || view.conflict
  return <form ref={fields} className="app-form" noValidate onSubmit={send}>
    {view.closed && <p className="app-note">{view.preview ? words.preview : words.closed}</p>}
    {view.conflict && <div role="alert" className="app-form-end">
      <p>{words.conflict}</p>
      <button type="button" className="app-button" onClick={() => form.choose("theirs")}>{words.theirs}</button>
      <button type="button" className="app-button" onClick={() => form.choose("mine")}>{words.mine}</button>
    </div>}
    {block.fields.map((field, index) => {
      const problem = view.problems.find(item => item.field === field.name)
      return <Question key={field.name} field={field} id={`${id}_${index}`} index={index} value={writtenIn({ key: "", values: view.values }, field)} disabled={locked}
        problem={problem && saysOf(problem, field, all.form)} words={all} onChange={value => form.write(field.name, value)} />
    })}
    {!view.closed && <>
      <p className="app-note">{words.readers}</p>
      <div className="app-form-end">
        <button type="submit" className="app-button" data-main="" aria-disabled={view.busy === "sending" || view.conflict}>{view.busy === "sending" ? all.form.sending : block.submit ?? words.send}</button>
        <p role="status" className="app-note">{view.busy === "saving" ? words.saving : view.said === "sent" ? words.sent : [view.said === "saved" && words.saved, view.wasSent && (view.unsent ? words.unsent : words.sent)].filter(Boolean).join(" ")}</p>
      </div>
      <div className="app-form-end">
        <p role="alert" className="app-problem">{failed ? words.failed[failed] : ""}</p>
        {(failed === "offline" || failed === "server") && <button type="button" className="app-button" onClick={() => form.retry()}>{words.again}</button>}
      </div>
    </>}
  </form>
}
