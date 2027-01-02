"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Zap } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { apiFetch } from "@/lib/api-fetch"
import { V5CardFrame } from "./card-frame"
import type { SkillProposal } from "./proposal-model"
import type { V5CardContext } from "./types"

/**
 * K4 · "Save as a skill" (Harbor 4 skill card, screenshot 03; PRD R10).
 *
 * The agent already staged the SKILL.md for review through /skills/author;
 * Save skill is the existing review action (`POST /skills/proposed/approve`),
 * which imports it into the crew's Skills. "Not now" only hides the card: the
 * proposal stays in the Inbox, because declining in a chat should not destroy
 * what an admin may still want to review.
 */

export type SkillCardState = "drafting" | "proposed" | "saving" | "saved" | "dismissed" | "reviewed" | "failed"

export interface V5SkillProposalCardProps {
  proposal: SkillProposal
  state: SkillCardState
  agentName: string
  crewName?: string
  canSave: boolean
  error?: string
  onSave?: () => void
  onEdit?: () => void
  onDismiss?: () => void
}

export function V5SkillProposalCard({ proposal, state, agentName, crewName, canSave, error, onSave, onEdit, onDismiss }: V5SkillProposalCardProps) {
  const latch = useRef(false)
  if (state !== "saving") latch.current = false
  const team = crewName ? `the rest of ${crewName}` : "the rest of the crew"
  if (state === "drafting") {
    return <V5CardFrame label="Skill proposal" tone="skill" icon={<Zap />} testId="v5-skill-card" busy title="Drafting a skill…"
      subtitle={proposal.name || undefined}><div className="mt-3 flex flex-col gap-1.5"><Skeleton className="h-3 w-3/4" /><Skeleton className="h-3 w-1/2" /></div></V5CardFrame>
  }
  if (state === "failed") {
    return <V5CardFrame label="Skill proposal" tone="neutral" icon={<Zap />} testId="v5-skill-card" title="The skill couldn’t be proposed"
      subtitle={proposal.reason ? `Reason: ${proposal.reason}` : undefined} className="py-3" />
  }
  if (state === "saved") {
    return <V5CardFrame label="Skill proposal" tone="done" icon={<Zap />} testId="v5-skill-card" title={proposal.name}
      subtitle={`Saved to Skills · ${crewName ?? "the crew"} can use it`} trailing={<Check aria-hidden="true" className="size-4 text-success" />} className="py-3" />
  }
  if (state === "reviewed") {
    return <V5CardFrame label="Skill proposal" tone="neutral" icon={<Zap />} testId="v5-skill-card" title={proposal.name}
      subtitle="This proposal was already reviewed. See Skills." className="py-3" />
  }
  if (state === "dismissed") {
    return <p role="status" data-testid="v5-skill-card" data-state="dismissed" className="my-1 text-body text-muted-foreground">
      Not saved as a skill. The proposal stays in the Inbox for review.
    </p>
  }
  const saving = state === "saving"
  const save = () => { if (!saving && !latch.current && onSave) { latch.current = true; onSave() } }
  return <V5CardFrame label="Skill proposal" tone="skill" icon={<Zap />} testId="v5-skill-card" busy={saving}
    title={`Save as a skill: ${proposal.name}`}
    subtitle={proposal.description || `${agentName} can reuse it in any chat, and so can ${team}.`}
    footer={canSave ? <>
      <Button type="button" size="sm" disabled={saving} onClick={save} className="coarse:min-h-[44px]">{saving ? "Saving…" : "Save skill"}</Button>
      {onEdit && <Button type="button" size="sm" variant="outline" disabled={saving} onClick={onEdit} className="coarse:min-h-[44px]">Edit first</Button>}
      <Button type="button" size="sm" variant="ghost" disabled={saving} onClick={onDismiss} className="coarse:min-h-[44px]">Not now</Button>
    </> : undefined}>
    {proposal.steps.length > 0 && <ol className="mt-2.5 list-decimal space-y-1 pl-5 text-body text-foreground">
      {proposal.steps.map((step, index) => <li key={index} className="[overflow-wrap:anywhere]">{step}</li>)}
    </ol>}
    {!canSave && <p className="mt-2.5 text-body text-muted-foreground">An owner or admin reviews it in the Inbox before it is saved.</p>}
    {error && <p role="alert" className="mt-2 text-xs text-destructive">{error}</p>}
  </V5CardFrame>
}

const dismissKey = (ctx: V5CardContext, fileName: string) => `chat-v5-skill-dismissed:${JSON.stringify([ctx.workspaceId, ctx.userId, ctx.chatId, fileName])}`

/** K4 wired to the skills review routes. */
export function V5SkillProposalCardContainer({ proposal, ctx }: { proposal: SkillProposal; ctx: V5CardContext }) {
  const canSave = proposal.state === "proposed" && !!proposal.fileName && !!ctx.crewId && (ctx.viewerRole === "OWNER" || ctx.viewerRole === "ADMIN")
  const [state, setState] = useState<SkillCardState>(() => {
    if (proposal.state !== "proposed") return proposal.state
    try { if (proposal.fileName && sessionStorage.getItem(dismissKey(ctx, proposal.fileName)) === "1") return "dismissed" } catch { /* show it */ }
    return "proposed"
  })
  const [error, setError] = useState<string>()
  useEffect(() => { if (proposal.state !== "proposed") setState(proposal.state) }, [proposal.state])

  // A reloaded chat may show a proposal that was reviewed since. Only a
  // reviewer can list proposals; for anyone else the Inbox is the truth.
  useEffect(() => {
    if (!canSave || state !== "proposed") return
    const controller = new AbortController()
    apiFetch(`/api/v1/skills/proposed?${new URLSearchParams({ crew_id: ctx.crewId!, workspace_id: ctx.workspaceId })}`, { signal: controller.signal })
      .then(response => response.ok ? response.json() : null)
      .then((list: unknown) => {
        if (controller.signal.aborted || !Array.isArray(list)) return
        if (!list.some(item => item && typeof item === "object" && (item as { file_name?: unknown }).file_name === proposal.fileName)) setState(current => current === "proposed" ? "reviewed" : current)
      })
      .catch(() => { /* keep the actions; the review route answers authoritatively */ })
    return () => controller.abort()
  }, [canSave]) // eslint-disable-line react-hooks/exhaustive-deps -- once per mount

  const onSave = async () => {
    if (state === "saving" || !proposal.fileName || !ctx.crewId) return
    setState("saving"); setError(undefined)
    try {
      const response = await apiFetch(`/api/v1/skills/proposed/approve?${new URLSearchParams({ workspace_id: ctx.workspaceId })}`, {
        method: "POST", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ crew_id: ctx.crewId, file_name: proposal.fileName }),
      })
      if (response.ok) { setState("saved"); return }
      if (response.status === 404) { setState("reviewed"); return }
      setState("proposed")
      setError(response.status === 403 ? "Only owners and admins can save skills." : "The skill wasn’t saved. Try again.")
    } catch {
      setState("proposed")
      setError("The skill wasn’t saved. Check your connection and try again.")
    }
  }
  const onDismiss = () => {
    try { if (proposal.fileName) sessionStorage.setItem(dismissKey(ctx, proposal.fileName), "1") } catch { /* hidden for this view only */ }
    setState("dismissed")
  }
  return <V5SkillProposalCard proposal={proposal} state={state} agentName={ctx.agentName} crewName={ctx.crewName} canSave={canSave} error={error}
    onSave={() => void onSave()} onDismiss={onDismiss}
    onEdit={ctx.onEditSkill && proposal.fileName && ctx.crewId && state === "proposed" ? () => ctx.onEditSkill!({ crewId: ctx.crewId!, fileName: proposal.fileName!, slug: proposal.slug, name: proposal.name, description: proposal.description, body: proposal.body }) : undefined} />
}
