"use client"

import { useId, useRef, useState, type KeyboardEvent } from "react"
import { Check, Send } from "lucide-react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"
import { expiresIn, type QuestionModel } from "./decision-model"

/**
 * K2 · a question the agent asked, with options (Harbor 4 `.c5-q2`).
 *
 * Presentational. The container (question-card-container.tsx) owns the
 * request; this component owns only the reader's draft and the one guarantee
 * that matters for a decision: a second press while the first is in flight
 * does nothing (`submitting` from the container, plus a local latch for the
 * frame between the click and the container's re-render).
 */

export type QuestionSubmitState = "idle" | "submitting" | "saved" | "unknown" | "conflict" | "refused" | "invalid"

export interface V5QuestionCardProps {
  model: QuestionModel
  agentName: string
  agentAvatar?: React.ReactNode
  /** "you" when the viewer answered, a display name otherwise. */
  answeredByLabel?: string
  submitState?: QuestionSubmitState
  feedback?: string
  onAnswer?: (answer: string) => void
  onRetry?: () => void
  /** Answered, but the answer has not reached the agent as a message yet. */
  onContinue?: () => void
  continuePending?: boolean
}

export function V5QuestionCard({ model, agentName, agentAvatar, answeredByLabel, submitState = "idle", feedback, onAnswer, onRetry, onContinue, continuePending }: V5QuestionCardProps) {
  const otherId = useId()
  const [other, setOther] = useState("")
  const latch = useRef(false)
  if (submitState !== "submitting") latch.current = false
  const busy = submitState === "submitting"
  const locked = busy || submitState === "saved" || submitState === "unknown" || submitState === "refused"

  if (model.status !== "pending") return <AnsweredQuestion model={model} agentName={agentName} answeredByLabel={answeredByLabel} onContinue={onContinue} continuePending={continuePending} />

  const submit = (answer: string) => {
    const value = answer.trim()
    if (!value || locked || latch.current || !model.canAnswer || !onAnswer) return
    latch.current = true
    onAnswer(value)
  }
  const numbered = model.options.length
  const otherIndex = numbered + 1
  const onOtherKey = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Enter" && !event.nativeEvent.isComposing) { event.preventDefault(); submit(other) }
  }
  const expiry = expiresIn(model.expiresAt)
  return <section role="group" aria-label={`${agentName} asks`} aria-busy={busy || undefined} data-testid="v5-question-card"
    className="my-1 w-full max-w-[520px] rounded-[14px] border border-primary/45 bg-background p-3.5 text-sm">
    <div className="mb-2.5 flex items-center gap-2.5">
      {agentAvatar}
      <p className="text-[15px] font-semibold leading-snug text-foreground [overflow-wrap:anywhere]">{model.question}</p>
    </div>
    {model.canAnswer ? <div className="flex flex-col gap-1.5">
      {model.options.map((option, index) => <button key={option.value} type="button" disabled={locked}
        onClick={() => submit(option.value)}
        className="flex items-center gap-2.5 rounded-[10px] border border-border px-2.5 py-2 text-left text-foreground outline-none hover:border-muted-foreground hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-60 coarse:min-h-[44px]">
        <OptionKey n={index + 1} />
        <span className="flex min-w-0 flex-col">
          <span className="flex flex-wrap items-center gap-2 text-[13.5px] font-medium">
            <span className="[overflow-wrap:anywhere]">{option.label}</span>
            {option.recommended && <span className="rounded px-1.5 py-px text-[10.5px] font-semibold text-primary bg-primary/12">Recommended</span>}
          </span>
          {option.description && <span className="mt-px text-xs text-muted-foreground [overflow-wrap:anywhere]">{option.description}</span>}
        </span>
      </button>)}
      {model.allowOther && <div className="flex items-center gap-2.5 rounded-[10px] border border-border px-2.5 py-2 focus-within:ring-2 focus-within:ring-ring coarse:min-h-[44px]">
        <OptionKey n={otherIndex} />
        <label htmlFor={otherId} className="sr-only">{numbered ? "Another answer" : "Your answer"}</label>
        <input id={otherId} type="text" value={other} disabled={locked} maxLength={2000}
          placeholder={numbered ? "Something else…" : "Type your answer…"}
          onChange={event => setOther(event.target.value)} onKeyDown={onOtherKey}
          className="min-w-0 flex-1 bg-transparent text-[13.5px] text-foreground outline-none placeholder:text-muted-foreground" />
        {other.trim() && <Button type="button" size="icon-xs" variant="ghost" disabled={locked} aria-label="Send answer" onClick={() => submit(other)} className="coarse:size-11"><Send /></Button>}
      </div>}
    </div> : <p className="text-[13px] text-muted-foreground">Only a workspace manager can answer this.</p>}
    <SubmitFeedback state={submitState} feedback={feedback} onRetry={onRetry} />
    {model.canAnswer && <p className="mt-2.5 text-xs text-muted-foreground">
      {agentName} waits for your answer{model.inInbox ? " · it is also in your Inbox" : ""}{expiry ? ` · open ${expiry.replace(/^in /, "for ")}` : ""}
    </p>}
  </section>
}

function OptionKey({ n }: { n: number }) {
  return <span aria-hidden="true" className="grid size-[22px] shrink-0 place-items-center rounded-md border border-border text-[11.5px] tabular-nums text-muted-foreground">{n}</span>
}

function SubmitFeedback({ state, feedback, onRetry }: { state: QuestionSubmitState; feedback?: string; onRetry?: () => void }) {
  if (state === "submitting") return <p role="status" className="mt-2 text-xs text-muted-foreground">Sending your answer…</p>
  if (state === "unknown") return <div role="alert" className="mt-2 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
    <span>We couldn’t confirm your answer was saved.</span>
    {onRetry && <Button type="button" size="xs" variant="outline" onClick={onRetry} className="coarse:min-h-[44px]">Send the same answer again</Button>}
  </div>
  if (state === "conflict") return <p role="alert" className="mt-2 text-xs text-muted-foreground">This question changed or was answered somewhere else. Showing the current state…</p>
  if (state === "refused") return <p role="alert" className="mt-2 text-xs text-muted-foreground">You can no longer answer this question.</p>
  if (state === "invalid") return <p role="alert" className="mt-2 text-xs text-destructive">{feedback || "That answer wasn’t accepted. Try another one."}</p>
  return null
}

function AnsweredQuestion({ model, agentName, answeredByLabel, onContinue, continuePending }: {
  model: QuestionModel; agentName: string; answeredByLabel?: string; onContinue?: () => void; continuePending?: boolean
}) {
  if (model.status === "expired" || model.status === "cancelled") {
    return <div role="status" data-testid="v5-question-card" data-state={model.status} className="my-1 flex max-w-[520px] flex-col gap-0.5 text-[13px] text-muted-foreground">
      <span className="font-medium text-foreground [overflow-wrap:anywhere]">{model.question}</span>
      <span>{model.status === "expired" ? "This question expired without an answer." : "This question was withdrawn."}</span>
    </div>
  }
  const mine = answeredByLabel === "you"
  return <div data-testid="v5-question-card" data-state="answered" className="my-1 flex max-w-[520px] flex-col gap-1.5">
    <p role="status" className="flex items-start gap-1.5 text-[13px] text-muted-foreground">
      <Check aria-hidden="true" className="mt-0.5 size-[13px] shrink-0 text-success" />
      <span className="[overflow-wrap:anywhere]">
        {mine ? "You chose " : answeredByLabel ? `${answeredByLabel} chose ` : "Answered: "}
        <b className={cn("font-semibold text-foreground")}>{model.answer}</b>
        <span className="sr-only"> · {model.question}</span>
      </span>
    </p>
    {onContinue && <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
      <span>{agentName} hasn’t received this answer yet.</span>
      <Button type="button" size="xs" variant="outline" disabled={continuePending} onClick={onContinue} className="coarse:min-h-[44px]">Send it to {agentName}</Button>
    </div>}
  </div>
}
