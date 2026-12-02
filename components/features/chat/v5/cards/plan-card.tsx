"use client"

import { useEffect, useId, useState } from "react"
import { Check, ChevronDown, ChevronRight, HelpCircle, ListChecks } from "lucide-react"
import { cn } from "@/lib/utils"
import type { Plan, PlanStep } from "./plan-model"

/**
 * K1 · the agent's plan (Harbor 4 `.c5-plan`): steps with their state, "n of m
 * done" and a thin progress bar. A finished plan collapses to its header and
 * can be opened again; a plan that finishes while on screen collapses once,
 * and only if the reader has not opened it themselves.
 */
export function V5PlanCard({ plan }: { plan: Plan }) {
  const listId = useId()
  const [open, setOpen] = useState(!plan.complete)
  const [touched, setTouched] = useState(false)
  useEffect(() => { if (!touched) setOpen(!plan.complete) }, [plan.complete, touched])
  const pct = plan.total ? Math.round((plan.done / plan.total) * 100) : 0
  const progress = `${plan.done} of ${plan.total} done`
  return <section role="group" aria-label="Plan" data-testid="v5-plan-card"
    className="my-1.5 w-full max-w-[520px] rounded-xl border border-border bg-background px-3.5 py-3 text-sm">
    <button type="button" aria-expanded={open} aria-controls={listId}
      onClick={() => { setTouched(true); setOpen(value => !value) }}
      className="flex w-full items-center gap-2 rounded-md text-left outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
      <ListChecks aria-hidden="true" className="size-3.5 text-muted-foreground" />
      <span className="font-semibold text-foreground">Plan</span>
      <span className="ml-auto text-xs tabular-nums text-muted-foreground">{progress}</span>
      <span aria-hidden="true" className="h-1 w-16 overflow-hidden rounded-full bg-muted">
        <span className="block h-full rounded-full bg-primary motion-safe:transition-[width] motion-safe:duration-300" style={{ width: `${pct}%` }} />
      </span>
      {open ? <ChevronDown aria-hidden="true" className="size-3.5 text-muted-foreground" /> : <ChevronRight aria-hidden="true" className="size-3.5 text-muted-foreground" />}
    </button>
    {open && <ol id={listId} className="mt-2.5 flex flex-col gap-1.5">
      {plan.steps.map((step, index) => <PlanRow key={index} step={step} />)}
    </ol>}
  </section>
}

const STATE_LABEL: Record<PlanStep["state"], string> = { done: "Done", current: "In progress", waiting: "Waiting for you", pending: "Not started" }

function PlanRow({ step }: { step: PlanStep }) {
  return <li data-state={step.state} className={cn("flex items-center gap-2.5 text-[13.5px]",
    step.state === "done" && "text-muted-foreground line-through decoration-muted-foreground",
    (step.state === "current" || step.state === "waiting") && "font-medium text-foreground",
    step.state === "pending" && "text-muted-foreground")}>
    <span aria-hidden="true" className={cn("flex size-[18px] shrink-0 items-center justify-center rounded-full border-[1.5px] [&_svg]:size-[11px]",
      step.state === "done" && "border-primary bg-primary text-primary-foreground",
      step.state === "current" && "border-primary text-primary",
      step.state === "waiting" && "border-warn text-warn",
      step.state === "pending" && "border-border")}>
      {step.state === "done" ? <Check /> : step.state === "waiting" ? <HelpCircle /> : step.state === "current" ? <span className="size-1.5 rounded-full bg-primary motion-safe:animate-pulse" /> : null}
    </span>
    <span className="min-w-0 [overflow-wrap:anywhere]">{step.text}</span>
    <span className="sr-only"> · {STATE_LABEL[step.state]}</span>
  </li>
}
