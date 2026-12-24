"use client"

import type { FormField } from "@/lib/pages/app-kit/check"
import type { FormProblem } from "@/lib/pages/app-kit/form"
import type { AppWords } from "@/lib/pages/app-kit/language"

/** What the server found wrong with an answer, in the words of the App. */
export function saysOf(problem: FormProblem, field: FormField, words: AppWords["form"]): string {
  if (problem.code === "long" && problem.limit) return words.long(problem.limit)
  if (problem.code === "type" && field.kind === "number") return words.problem.number
  return Object.hasOwn(words.problem, problem.code) ? words.problem[problem.code as keyof typeof words.problem] : words.problem.other
}

/** One question with its field, for every kind of form. */
export function Question({ field, id, index, value, problem, disabled, words: { yes, no, form: words }, onChange }: {
  field: FormField; id: string; index: number; value: string; problem?: string; disabled?: boolean; words: AppWords; onChange: (value: string) => void
}) {
  const label = <>{field.label}{field.required && <span className="app-note"> ({words.required})</span>}</>
  const note = problem ? `${id}_problem` : undefined
  const says = problem && <p id={note} className="app-problem">{problem}</p>
  if (field.kind === "yes_no") {
    const answers = [["yes", yes], ["no", no], ...(field.required ? [] : [["", words.unanswered]])]
    return <fieldset className="app-field" data-app-field={index} disabled={disabled} aria-describedby={note}>
      <legend>{label}</legend>
      <div className="app-answers">{answers.map(([answer, name]) => <label key={answer}>
        <input type="radio" name={id} checked={value === answer} aria-invalid={problem ? true : undefined} onChange={() => onChange(answer)} />{name}
      </label>)}</div>
      {says}
    </fieldset>
  }
  const common = { id, disabled, "aria-required": field.required || undefined, "aria-invalid": problem ? true : undefined, "aria-describedby": note }
  return <div className="app-field" data-app-field={index}>
    <label htmlFor={id}>{label}</label>
    {field.kind === "choice"
      ? <select {...common} value={value} onChange={event => onChange(event.target.value)}>
        <option value="">{words.choose}</option>{field.options?.map(option => <option key={option} value={option}>{option}</option>)}
      </select>
      : field.kind === "long_text" ? <textarea {...common} rows={4} value={value} onChange={event => onChange(event.target.value)} />
        : <input {...common} type={field.kind === "date" ? "date" : "text"} inputMode={field.kind === "number" ? "decimal" : undefined} autoComplete="off" value={value} onChange={event => onChange(event.target.value)} />}
    {says}
  </div>
}
