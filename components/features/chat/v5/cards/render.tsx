"use client"

import type { ReactNode } from "react"
import { Clock } from "lucide-react"
import type { TurnPart } from "@/hooks/use-chat"
import type { DecisionRef } from "@/lib/chat-e2-cards"
import { ArtifactToolCard } from "../../artifact-context/projects/artifact-tool-card"
import { ContentRequestCard, contentRequestOfTool } from "../../artifact-context/content/content-request-card"
import { CraftCreatedCard, craftCreatedOfTool } from "../../artifact-context/craft/craft-created-card"
import { CraftConfirmationCard, craftConfirmationOfTool } from "../../artifact-context/craft/craft-confirmation-card"
import { CraftConfirmationOutcomes } from "../../artifact-context/craft/craft-confirmation-outcome"
import { isArtifactToolName } from "../../artifact-context/projects/tool-result"
import { isGridCraftWriteToolName, isSheetApplyToolName } from "../../artifact-context/sheet/sheet-tool-result"
import { V5ApprovalCardContainer } from "./approval-card-container"
import { decisionsForTurn, isApprovalDecision, isQuestionDecision } from "./decision-model"
import { V5PlanCard } from "./plan-card"
import { isPlanPart, planFromPart } from "./plan-model"
import { draftingDocumentTitle, isDocumentCreatePart, isRoutineDraftPart, isSkillAuthorPart, routineProposalFromPart, skillProposalFromPart } from "./proposal-model"
import { V5QuestionCardContainer } from "./question-card-container"
import { V5DocumentResultCard, V5ResultCard } from "./result-card"
import { V5RoutineProposalCardContainer } from "./routine-proposal-card"
import { V5SkillProposalCardContainer } from "./skill-proposal-card"
import { isTool, toolNameOf, toolOutcomeOf } from "./tool-part"
import { V5MemoryProposalCardContainer } from "./memory-proposal-card"
import { isProposeMemoryPart, memoryProposalFromPart } from "./memory-proposal-model"
import type { V5CardContext } from "./types"

export interface RenderV5CardOptions {
  /** The tool_result part paired with `part`, when the stream sent one. */
  result?: TurnPart
  /** Id of the newest plan part in the turn; older plan snapshots render nothing. */
  latestPlanId?: string
  /** The run this part belongs to, to mark the plan step that waits on the person. */
  runId?: string
  /** Failed proposal attempts the agent retried (foldedProposalAttempts): they stay activity rows. */
  folded?: ReadonlySet<string>
  /** The turn's parts, to fold a task-list plan (TaskCreate/TaskUpdate) from its calls. */
  turnParts?: readonly TurnPart[]
}

/**
 * Maps ONE turn part to its v5 card. Returns:
 *  - a ReactNode — render it in place of the generic tool row;
 *  - null — the part is consumed by a card and must render nothing (an
 *    `ask_person` call, whose card comes from the decision; a superseded plan);
 *  - undefined — not a card; the turn renderer shows the part as usual.
 *
 * Decisions and saved documents are not parts; mount them once per exchange
 * with <V5TurnCards>. See README.md.
 */
export function renderV5Card(part: TurnPart, ctx: V5CardContext, opts: RenderV5CardOptions = {}): ReactNode | null | undefined {
  if (isPlanPart(part)) {
    if (opts.latestPlanId && opts.latestPlanId !== part.id) return null
    const runId = opts.runId ?? part.run_id
    const waitingForYou = !!runId && ctx.decisions.some(ref => ref.anchor.run_id === runId && ref.decision.status === "pending")
    const plan = planFromPart(part, { waitingForYou, streaming: ctx.turnStreaming, turnParts: opts.turnParts })
    return plan ? <V5PlanCard key={part.id} plan={plan} /> : undefined
  }
  if (part.type !== "tool_call" && part.type !== "activity") return undefined
  const name = toolNameOf(part)
  if (isTool(name, "ask_person")) return null
  if (opts.folded?.has(part.id)) return undefined
  if (ctx.memoryReview && isProposeMemoryPart(part)) {
    // A failed call stays an activity row (the agent sees the error and calls again).
    if (toolOutcomeOf(part, opts.result)?.isError) return undefined
    const proposal = memoryProposalFromPart(part, opts.result, !!ctx.turnStreaming)
    // While it runs, the working line says what the agent is doing.
    return proposal ? <V5MemoryProposalCardContainer key={part.id} proposal={proposal} partId={part.id} ctx={ctx} /> : null
  }
  if (isSkillAuthorPart(part)) {
    const proposal = skillProposalFromPart(part, opts.result, ctx.turnStreaming)
    return proposal ? <V5SkillProposalCardContainer key={part.id} proposal={proposal} ctx={ctx} /> : undefined
  }
  if (isRoutineDraftPart(part)) {
    const proposal = routineProposalFromPart(part, opts.result, ctx.turnStreaming)
    return proposal ? <V5RoutineProposalCardContainer key={part.id} proposal={proposal} ctx={ctx} /> : undefined
  }
  if (isDocumentCreatePart(part)) {
    const running = !opts.result && (!part.activity || part.activity.state === "running" || part.activity.state === "input_streaming")
    // The saved card comes from <V5TurnCards>; the call itself only says "Drafting…".
    return running && ctx.turnStreaming ? <V5ResultCard key={part.id} title={draftingDocumentTitle(part)} drafting /> : null
  }
  const created = craftCreatedOfTool(part, opts.result)
  if (created && ctx.workspaceId) return <CraftCreatedCard key={part.id} pageId={created} workspaceId={ctx.workspaceId} chatId={ctx.chatId} live={ctx.turnStreaming ?? false} />
  if (ctx.agentId) {
    const request = contentRequestOfTool(part, opts.result)
    if (request) return <ContentRequestCard key={part.id} requestId={request} workspaceId={ctx.workspaceId} agentId={ctx.agentId} chatId={ctx.chatId} />
    const confirmation = craftConfirmationOfTool(part, opts.result)
    if (confirmation) return <CraftConfirmationCard key={part.id} confirmation={confirmation} workspaceId={ctx.workspaceId} agentId={ctx.agentId} chatId={ctx.chatId} group={opts.runId ?? part.run_id} />
  }
  if (isSheetApplyToolName(name) || isGridCraftWriteToolName(name) || isArtifactToolName(name)) {
    return <ArtifactToolCard key={part.id} call={part} result={opts.result} turnStreaming={ctx.turnStreaming ?? false} />
  }
  return undefined
}

/**
 * The cards of one exchange that do not come from a part: questions and
 * approvals anchored to the run or its trigger message, documents the server
 * saved for the run, and how a Craft change it asked about ended. Mount it after the exchange's last part.
 */
export function V5TurnCards({ runId, triggerMessageId, ctx }: { runId?: string; triggerMessageId?: string; ctx: V5CardContext }) {
  const decisions = decisionsForTurn(ctx.decisions, { runId, triggerMessageId })
  const documents = runId ? (ctx.documents ?? []).filter(doc => doc.run_id === runId) : []
  const outcomes = ctx.turnStreaming ? null : <CraftConfirmationOutcomes group={runId} />
  if (decisions.length === 0 && documents.length === 0) return outcomes
  return <div className="flex flex-col" data-testid="v5-turn-cards">
    {outcomes}
    {documents.map(doc => <V5DocumentResultCard key={`doc:${doc.page_id}`} result={doc} ctx={ctx} />)}
    {decisions.map(ref => renderDecision(ref, ctx))}
  </div>
}

/**
 * A pending approval while the run cannot start at all (no model credential,
 * spent budget): one quiet line that says the order, never a second actionable
 * block beside the "can't run" one. The card returns once the run can start.
 */
export function V5ApprovalWaits({ agentName, block }: { agentName: string; block: "missing_credential" | "budget_reached" }) {
  const first = block === "missing_credential" ? "a model credential is added" : "the budget is raised"
  return (
    <p data-testid="v5-approval-waits" className="my-1.5 flex items-center gap-2 text-label text-muted-foreground">
      <Clock className="size-3.5 shrink-0" aria-hidden="true" />
      <span>This run also needs approval. You can allow it once {first} and {agentName} can run.</span>
    </p>
  )
}

export function renderDecision(ref: DecisionRef, ctx: V5CardContext): ReactNode {
  const key = `${ref.decision.source.type}:${ref.decision.source.id}`
  if (isQuestionDecision(ref)) return <V5QuestionCardContainer key={key} reference={ref} ctx={ctx} />
  if (isApprovalDecision(ref)) {
    if (ctx.runBlocked && ref.decision.status === "pending") return <V5ApprovalWaits key={key} agentName={ctx.agentName} block={ctx.runBlocked} />
    return <V5ApprovalCardContainer key={key} reference={ref} ctx={ctx} />
  }
  return null
}
