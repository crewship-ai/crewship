"use client"

import { CalendarClock } from "lucide-react"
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
 * too — the schedule is edited in the same place. Cost per run is shown only
 * when a source states it; drafts do not, so it is omitted.
 */
export function V5RoutineProposalCard({ proposal, costPerRun, onOpen }: {
  proposal: RoutineProposal
  costPerRun?: string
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
      title="The routine draft wasn’t saved" subtitle="Ask again to retry." />
  }
  const subtitle = [proposal.when || null, costPerRun ? `about ${costPerRun} a run` : null].filter(Boolean).join(" · ")
  const url = proposal.editorUrl
  return <V5CardFrame label="Routine proposal" tone="routine" icon={<CalendarClock />} testId="v5-routine-card"
    title={proposal.name} subtitle={subtitle || "Draft routine"}
    footer={url && onOpen ? <>
      <Button type="button" size="sm" onClick={() => onOpen(url, "publish")} className="coarse:min-h-[44px]">Create routine</Button>
      <Button type="button" size="sm" variant="outline" onClick={() => onOpen(url, "schedule")} className="coarse:min-h-[44px]">Change time</Button>
    </> : undefined} />
}

export function V5RoutineProposalCardContainer({ proposal, ctx }: { proposal: RoutineProposal; ctx: V5CardContext }) {
  const open = ctx.onOpenRoutineDraft
  return <V5RoutineProposalCard proposal={proposal} onOpen={open ? url => open(url) : undefined} />
}
