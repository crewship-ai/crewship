"use client"

import { useQuery } from "@tanstack/react-query"
import { CalendarClock } from "lucide-react"
import { fetchRoutineCostEstimate, type RoutineCostEstimate } from "@/lib/chat-v5-api"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { V5CardFrame } from "./card-frame"
import type { RoutineProposal } from "./proposal-model"
import type { V5CardContext } from "./types"

/**
 * K5 · routine proposal (Harbor 4 routine card, PRD R10). The agent saved a
 * routine DRAFT with `save_routine_draft`; a routine is published only in the
 * routine editor (recipe, test run, publish), so both actions open that draft
 * there. "Create routine" opens it ready to publish; "Change time" opens it
 * too — the schedule is edited in the same place. Cost per run comes from
 * the routine's cost estimate (routineCostLine): an amount with how it was
 * worked out, "not known yet", or nothing for a viewer who may not see costs.
 */
export function V5RoutineProposalCard({ proposal, cost, onOpen }: {
  proposal: RoutineProposal
  cost?: RoutineCostLine | null
  onOpen?: (editorUrl: string, focus: "publish" | "schedule") => void
}) {
  if (proposal.state === "drafting") {
    return <V5CardFrame label="Routine proposal" tone="routine" icon={<CalendarClock />} testId="v5-routine-card" busy
      title="Drafting a routine…" subtitle={proposal.name || undefined}>
      <div className="mt-3"><Skeleton className="h-3 w-2/3" /></div>
    </V5CardFrame>
  }
  if (proposal.state === "failed") {
    return <V5CardFrame label="Routine proposal" tone="neutral" icon={<CalendarClock />} testId="v5-routine-card" className="py-3"
      title="The routine draft wasn’t saved" subtitle={proposal.reason ? `Reason: ${proposal.reason}` : undefined} />
  }
  const url = proposal.editorUrl
  return <V5CardFrame label="Routine proposal" tone="routine" icon={<CalendarClock />} testId="v5-routine-card"
    title={proposal.name} subtitle={proposal.when || "Draft routine"}
    footer={url && onOpen ? <>
      <Button type="button" size="sm" onClick={() => onOpen(url, "publish")} className="coarse:min-h-[44px]">Create routine</Button>
      <Button type="button" size="sm" variant="outline" onClick={() => onOpen(url, "schedule")} className="coarse:min-h-[44px]">Change time</Button>
    </> : undefined}>
    {cost && <p data-testid="v5-routine-cost" title={cost.basis || undefined} className="mt-2 text-label text-muted-foreground">
      {cost.text}{cost.method && <span data-testid="v5-routine-cost-method"> · {cost.method}</span>}{cost.basis && <span className="sr-only"> · {cost.basis}</span>}
    </p>}
  </V5CardFrame>
}

export interface RoutineCostLine {
  text: string
  /** The server's one sentence on how the estimate was computed (tooltip, screen readers). */
  basis: string
  /** A short visible label for how it was worked out, e.g. "based on recent runs"; empty when there is none. */
  method?: string
}

/** The visible method label of an estimate (K5). An unknown method says nothing rather than guess. */
export function routineCostMethodLabel(method: string | undefined, sampleRuns?: number): string {
  switch (method) {
    case "recent_runs": return sampleRuns === 1 ? "based on the last run" : sampleRuns && sampleRuns > 1 ? `based on the last ${sampleRuns} runs` : "based on recent runs"
    // The estimate does not say how many agent steps there are, so the label is the same for one or many.
    case "agent_history": return "based on recent agent runs"
    case "no_model_steps": return "no step calls a model"
    default: return ""
  }
}

/** What the card says about cost per run; null when it says nothing (no cost visibility). */
export function routineCostLine(estimate: RoutineCostEstimate | undefined): RoutineCostLine | null {
  if (!estimate || !("estimate_usd" in estimate) || estimate.estimate_usd === undefined) return null
  const basis = typeof estimate.basis === "string" ? estimate.basis : ""
  const usd = estimate.estimate_usd
  if (estimate.method === "unknown" || usd === null || !Number.isFinite(usd)) return { text: "Cost per run not known yet", basis, method: "" }
  const amount = usd > 0 && usd < 0.01 ? "< $0.01" : `≈ $${usd.toFixed(2)}`
  return { text: `${amount} per run`, basis, method: routineCostMethodLabel(estimate.method, estimate.sample_runs) }
}

/** The routine's workspace and draft slug, from the editor link the draft save returned. */
export function routineDraftRef(editorUrl: string | undefined): { workspaceId: string; slug: string } | null {
  if (!editorUrl) return null
  const params = new URLSearchParams(editorUrl.split("?")[1] ?? "")
  const workspaceId = params.get("workspace") ?? ""
  const slug = params.get("draft") ?? ""
  return workspaceId && slug ? { workspaceId, slug } : null
}

export function V5RoutineProposalCardContainer({ proposal, ctx }: { proposal: RoutineProposal; ctx: V5CardContext }) {
  const open = ctx.onOpenRoutineDraft
  // Costs are for owners and admins (the server leaves the amount out for anyone else); a known other
  // role does not ask at all. An unknown role asks, and the server decides.
  const mayCost = !ctx.viewerRole || ctx.viewerRole === "OWNER" || ctx.viewerRole === "ADMIN"
  const ref = proposal.state === "proposed" && mayCost ? routineDraftRef(proposal.editorUrl) : null
  // Loading or a failed read says nothing: the cost line is extra, the card stands without it.
  const estimate = useQuery({
    queryKey: ["chat-v5", "routine-cost", ref?.workspaceId, ref?.slug],
    queryFn: () => fetchRoutineCostEstimate(ref!.workspaceId, ref!.slug),
    enabled: !!ref, retry: false, staleTime: 60_000,
  })
  return <V5RoutineProposalCard proposal={proposal} cost={routineCostLine(estimate.data)} onOpen={open ? url => open(url) : undefined} />
}
