"use client"

import { useId, useRef, useState, type FormEvent } from "react"
import type { FormBlock } from "@/lib/pages/app-kit/check"
import { draftId, draftOf, dropDraft, keepDraft, newDraft, writtenIn, type Draft, type Sent } from "@/lib/pages/app-kit/form"
import { valueOf } from "@/lib/pages/app-kit/values"
import type { DashboardDocument } from "@/lib/pages/artifact-dashboard"
import { AnswersFields } from "./answers-block"
import { useAppKit } from "./context"
import { BlockTitle } from "./data-blocks"
import { Question, saysOf } from "./form-question"

const ENTRIES = 50

export function FormView({ block, id }: { block: FormBlock; id: string }) {
  const { access, source: { answers, place }, words } = useAppKit()
  const draft = draftId(place, block.id)
  return <section className="app-card" aria-labelledby={`${id}_title`}>
    <BlockTitle id={id} title={block.title} />
    {block.answers ? answers ? <AnswersFields block={block} id={id} form={answers.form(block)} /> : <OnlyQuestions block={block} id={id} /> : <>
      <p className="app-note mb-3">{words.form.hidden}</p>
      {access.forms === "open" ? <Fields key={draft} block={block} id={id} draft={draft} /> : <p className="app-note">{words.form.old}</p>}
    </>}
    {access.remove && block.collection && <Entries block={block} collection={block.collection} />}
  </section>
}

/** For a member: what a client is asked. Only the client's own answers belong here, so nothing can be written. */
function OnlyQuestions({ block, id }: { block: FormBlock; id: string }) {
  const { words, source } = useAppKit()
  return <div className="app-form">
    {!source.guest && <p className="app-note">{words.form.own.preview}</p>}
    {block.fields.map((field, index) => <Question key={field.name} field={field} id={`${id}_${index}`} index={index} value="" disabled words={words} onChange={() => {}} />)}
  </div>
}

function Fields({ block, id, draft: draftKey }: { block: FormBlock; id: string; draft: string }) {
  const { lang, source: { actions, version }, words: all } = useAppKit()
  const words = all.form
  const [draft, setDraft] = useState(() => draftOf(draftKey))
  // What was said about one version does not hold for the next.
  const [state, setState] = useState<"" | "sending" | { version: number; sent: Sent }>("")
  const latest = useRef(draft)
  const form = useRef<HTMLFormElement>(null)
  const change = (next: Draft) => { latest.current = next; setDraft(next) }

  const write = (name: string, value: string) => {
    const next = { ...latest.current, values: { ...latest.current.values, [name]: value } }
    keepDraft(draftKey, next)
    change(next)
    // So that the next "Saved" is news again.
    if (typeof state === "object" && state.sent.saved) setState("")
  }
  const send = async (event: FormEvent) => {
    event.preventDefault()
    if (!actions || state === "sending") return
    let sending = latest.current
    // A date that is only half written has no value, only this flag.
    const half = block.fields.filter((field, index) => {
      const input = form.current?.querySelector<HTMLInputElement>(`[data-app-field="${index}"] input`)
      return field.kind === "date" && input?.validity.badInput
    })
    if (half.length) sending = { ...sending, values: { ...sending.values, ...Object.fromEntries(half.map(field => [field.name, "?"])) } }
    setState("sending")
    const typed = latest.current
    const sent = await actions.send(block, sending, lang)
    setState({ version, sent })
    if (sent.saved) {
      dropDraft(draftKey, typed)
      // Answers changed while these were on their way are the next entry.
      const next = latest.current === typed ? newDraft() : { ...newDraft(), values: latest.current.values }
      if (latest.current !== typed) keepDraft(draftKey, next)
      change(next)
      void actions.refresh()
      return
    }
    if (sent.reason === "unknown" && !latest.current.uncertain) {
      const uncertain = { ...latest.current, uncertain: true }
      keepDraft(draftKey, uncertain)
      change(uncertain)
    }
    const first = block.fields.findIndex(field => sent.problems.some(problem => problem.field === field.name))
    if (first >= 0) form.current?.querySelector<HTMLElement>(`[data-app-field="${first}"] :is(input, select, textarea)`)?.focus()
  }

  // A version that waited for this answer opens right after it is saved, and the answer is still saved.
  const result = typeof state === "object" && (state.version === version || state.sent.saved) ? state.sent : null
  const problems = result && !result.saved ? result.problems : []
  const says = (reason: Exclude<Sent, { saved: true }>["reason"]) => reason === "answers" ? words.correct
    // The first try may have been saved, so "nothing was saved" would be a guess.
    : draft.uncertain && reason !== "unknown" && reason !== "empty" ? words.uncertain : words.failed[reason]
  return <form ref={form} className="app-form" noValidate onSubmit={event => void send(event)}>
    {block.fields.map((field, index) => {
      const problem = problems.find(item => item.field === field.name)
      return <Question key={field.name} field={field} id={`${id}_${index}`} index={index} value={writtenIn(draft, field)}
        problem={problem && saysOf(problem, field, words)} words={all} onChange={value => write(field.name, value)} />
    })}
    <p className="app-note">{words.readers}{block.author && ` ${words.signed}`}</p>
    <div className="app-form-end">
      <button type="submit" className="app-button" data-main="" aria-disabled={state === "sending"}>{state === "sending" ? words.sending : block.submit ?? words.send}</button>
      <p role="status" className="app-note">{result?.saved ? words.saved : ""}</p>
    </div>
    <p role="alert" className="app-problem">{result && !result.saved ? says(result.reason) : ""}</p>
  </form>
}

/** The rows of the form's collection, newest first, for a person who may delete them. */
function Entries({ block, collection }: { block: FormBlock; collection: string }) {
  const { source: { actions, data }, words: { form: words }, write } = useAppKit()
  const [open, setOpen] = useState(false)
  const [asked, setAsked] = useState("")
  const [kept, setKept] = useState("")
  const [busy, setBusy] = useState(false)
  const [said, setSaid] = useState("")
  const summary = useRef<HTMLElement>(null)
  const heading = useId()
  const documents = data.state === "ready" ? data.collections.get(collection)?.documents ?? [] : []
  if (!documents.length && !said) return null
  const sent = (entry: DashboardDocument) => { const at = valueOf(entry, "sent_at"); return typeof at === "string" ? at : entry.updated_at }
  const shown = open ? [...documents].sort((a, b) => Date.parse(sent(b)) - Date.parse(sent(a)) || (a.id < b.id ? -1 : 1)).slice(0, ENTRIES) : []

  const remove = async (entry: DashboardDocument) => {
    if (!actions || busy) return
    setBusy(true)
    const result = await actions.removeEntry(collection, entry)
    setBusy(false)
    setAsked("")
    setSaid(result === "removed" ? words.removed : words.notRemoved[result])
    // The button that had the focus is gone.
    summary.current?.focus()
    void actions.refresh()
  }
  return <details className="app-entries" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary ref={summary} id={heading}>{words.entries(write.number(documents.length))}</summary>
    <p role="status" className="app-note">{said}</p>
    {shown.length < documents.length && open && <p className="app-note">{words.newest(write.number(shown.length), write.number(documents.length))}</p>}
    <ul aria-labelledby={heading}>{shown.map(entry => <li key={entry.id}>
      <p className="app-note">{write.value(sent(entry), "datetime")} · {entry.source_label}</p>
      <dl>{block.fields.map(field => {
        const value = valueOf(entry, field.name)
        return value === null ? null : <div key={field.name}><dt>{field.label}</dt><dd>{write.value(value, field.kind === "date" ? "date" : field.kind === "number" ? "number" : "text")}</dd></div>
      })}</dl>
      {asked === entry.id
        ? <div className="app-form-end" role="group" aria-label={words.ask}>
          <p>{words.ask}</p>
          <button type="button" className="app-button" autoFocus onClick={() => { setAsked(""); setKept(entry.id) }}>{words.keep}</button>
          <button type="button" className="app-button" data-danger="" aria-disabled={busy} onClick={() => void remove(entry)}>{words.remove}</button>
        </div>
        : <button type="button" className="app-button" autoFocus={kept === entry.id} onClick={() => { setSaid(""); setAsked(entry.id) }}>{words.remove}</button>}
    </li>)}</ul>
  </details>
}
