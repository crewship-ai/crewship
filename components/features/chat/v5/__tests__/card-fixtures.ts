import { DecisionRefSchema, type DecisionRef } from "@/lib/chat-e2-cards"
import type { V5CardContext } from "../cards/types"

type Decision = DecisionRef["decision"]

const base = {
  event_id: "decision:source-1", operation_id: "", kind: "decision", verb: "asked",
  entity: { id: "source-1", identifier: "", workspace_id: "ws" },
  provenance: { actor: { type: "agent", id: "agent-1" }, at: "2026-12-01T08:00:00Z" },
  anchor: { trigger_message_id: "trigger-1", run_id: "run-1", run_status: "running" },
  revision_at_action: { revision: 1, aggregate_revision: 1 },
}

export function askRef(over: Partial<Decision> = {}, id = "source-1"): DecisionRef {
  return DecisionRefSchema.parse({
    ...base, event_id: `decision:${id}`, entity: { ...base.entity, id },
    decision: {
      schema_version: 1, source: { type: "escalation", id, version: "v1" }, decision_type: "information", status: "pending",
      title: "Which source should I use?",
      fields: [{ id: "answer", type: "choice", label: "Answer", required: true, allow_other: true, options: [
        { value: "Reuters", label: "Reuters", description: "Fast, paywalled", recommended: true },
        { value: "AP", label: "AP" },
        { value: "Both", label: "Both", description: "Slower" },
      ] }],
      expires_at: null, allowed_actions: ["view", "answer"], resolution: null, in_inbox: true,
      ...over,
    },
  })
}

export function approvalRef(over: Partial<Decision> = {}, id = "approval-1"): DecisionRef {
  return DecisionRefSchema.parse({
    ...base, event_id: `decision:${id}`, entity: { ...base.entity, id },
    decision: {
      schema_version: 1, source: { type: "run_approval", id, version: "v1" }, decision_type: "whole_run_approval", status: "pending",
      title: "crew-whole-run-approval: RequireWhen predicate matched", fields: [],
      expires_at: null, allowed_actions: ["view", "approve", "reject"], resolution: null,
      ...over,
    },
  })
}

export function cardCtx(over: Partial<V5CardContext> = {}): V5CardContext {
  return {
    workspaceId: "ws", chatId: "chat-1", userId: "viewer", agentName: "Scout",
    decisions: [], reconcileDecisions: () => {}, evictDecision: () => {},
    ...over,
  }
}
