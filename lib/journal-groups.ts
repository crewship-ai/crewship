/**
 * Group ↔ entry-type plumbing for server-side filtering.
 *
 * The Timeline UI lets users mute groups (e.g., "container") via the
 * type-chip row. The mute state used to be applied purely client-side,
 * which silently broke when the loaded buffer hit its 5,000-entry cap:
 * muting "container" might leave only stale `exec.command` entries
 * because the server already returned the most recent 5,000 rows
 * (mostly container metrics). Pushing the mute to the server fixes it.
 *
 * This module owns the inverse map: given a set of muted groups,
 * return the list of entry types to EXCLUDE on the server side.
 */
import { type EntryGroup } from "./journal-style"

// Source-of-truth list of every entry type that maps to a non-"other"
// group. Kept here rather than re-deriving from journal-style.ts at
// runtime — listing the types explicitly means a stray new entry type
// without a TYPE_TO_GROUP mapping doesn't accidentally vanish from
// "Workspace" filtering (since it would default to group="other").
//
// The duplication is deliberate but it is NOT unchecked: the two maps
// drifted (hook.dispatch_error was excluded server-side here while the
// client still called it "other"), so lib/__tests__/journal-groups.test.ts
// now asserts they agree in both directions and that every entry type the
// Go backend can emit appears in both.
export const ENTRY_TYPES_BY_GROUP: Record<EntryGroup, string[]> = {
  exec: ["exec.command", "exec.output_chunk"],
  network: ["network.egress", "network.port_opened", "network.port_closed"],
  file: ["file.written"],
  container: ["container.metrics", "container.snapshot", "agent.status_change"],
  run: [
    "run.started",
    "run.completed",
    "run.failed",
    "run.cancelled",
    "run.recovered_stop",
    "run.timeout",
    "run.session_init",
    "run.mcp_environment",
    "run.agent_span",
    "work.accepted",
    "work.claimed",
    "work.needs_reconciliation",
    "work.lease_lost",
  ],
  routine: [
    "pipeline.published",
    "pipeline.run.started",
    "pipeline.run.completed",
    "pipeline.run.failed",
    "pipeline.step.started",
    "pipeline.step.completed",
    "pipeline.step.failed",
    "pipeline.step.validation_failed",
    "pipeline.step.skipped",
    "pipeline.step.retrying",
    "pipeline.step.container_ready",
    "pipeline.step.agent_wait",
    "pipeline.dry_run",
    "pipeline.schedule.circuit_breaker_tripped",
    "pipeline.schedule.missed_occurrences",
    "pipeline.webhook.fire_failed",
    "pipeline.runs_swept",
    "automation.throttled",
    "automation.depth_exceeded",
    "automation.enqueue_failed",
  ],
  keeper: [
    "keeper.request",
    "keeper.decision",
    "keeper.rule_auto_tuned",
    "guardrail.input_blocked",
    "guardrail.output_blocked",
    "credential.auto_assign_failed",
    "credential.auto_assign_empty",
    "credential.revealed",
    "credential.reveal_policy_changed",
    "credential.sensitivity_lowered",
    "credential.lease_issued",
  ],
  peer: [
    "peer.conversation",
    "peer.escalation",
    "escalation.source_classified",
    "message.broadcast",
    "agent.mentioned",
    "notification.delivered",
    "notification.failed",
    "notification.dropped",
  ],
  assignment: [
    "assignment.created",
    "assignment.running",
    "assignment.completed",
    "assignment.failed",
    "assignment.refused",
    "assignment.cancelled",
    "assignment.hard_stopped",
    "task.delegated",
  ],
  approval: [
    "approval.requested",
    "approval.granted",
    "approval.denied",
    "approval.timeout",
    "approval.cancelled",
    "approval.source_retired",
    "approval.trust_granted",
    "approval.trust_revoked",
    "approval.auto_tuning_reset",
  ],
  mission: [
    "mission.status_change",
    "mission.comment",
    "crew.action",
    "mission.created",
    "mission.assigned",
  ],
  cost: ["cost.incurred", "budget.warning", "budget.exceeded", "llm.call", "llm.cache_hit"],
  skill: [
    "skill.assigned",
    "skill.unassigned",
    "skill.imported",
    "skill.deleted",
    "skill.locked",
    "skill.unlocked",
    "skill.write_blocked",
    "skill.archived",
    "skill.restored",
    "skill.invoked",
  ],
  memory: [
    "memory.updated",
    "memory.consolidated",
    "memory.priority_changed",
    "summary.generated",
    "memory.write_rejected",
    "memory.write_verifier_blocked",
    "memory.consolidation_proposed",
    "memory.searched",
    "memory.versions_swept",
    "memory.config_updated",
    "memory.skill_proposed",
    "memory.skill_approved",
    "memory.skill_rejected",
  ],
  system: [
    "system.compaction",
    "system.migration",
    "system.hook_toggled",
    "system.consolidation_triggered",
    "system.consolidation_completed",
    "checkpoint.created",
    "checkpoint.restored",
    "fork.created",
    "backup.chain_resigned",
    "hook.fired",
    "hook.blocked",
    "hook.dispatch_error",
    "eval.run_started",
    "eval.metric",
    "eval.regression_detected",
    "agent.error",
    "agent.caller_unproven",
    "onboarding.proposal_applied",
    "queue.sweeper_pumped",
    "policy.changed",
  ],
  audit: [
    "audit.entity_created",
    "audit.entity_updated",
    "audit.entity_deleted",
    "audit.entity_restored",
    "invitation.created",
    "invitation.reissued",
    "invitation.revoked",
    "invitation.accepted",
    "member.access_changed",
    "member.owner_created",
    "member.capabilities_changed",
    "member.added",
    "crew.member_changed",
    "member.role_changed",
    "member.removed",
    "workspace.deleted",
  ],
  provisioning: [
    "provisioning.queued",
    "provisioning.building",
    "provisioning.complete",
    "provisioning.failed",
    "provisioning.build_failed",
    "provisioning.step",
    "sidecar.stale",
    "sidecar.recreated",
    "image.stale",
  ],
  chat: ["chat.user_message", "chat.agent_response", "conversation.compacted"],
  page: [
    "page.produce_denied",
    "page.panel.updated",
    "page.panel.stale",
    "page.panel.recovered",
    "page.wake.fired",
    "page.action.dispatched",
    "page.spec.changed",
    "page.grant_added",
    "page.grant_removed",
    "page.folder_changed",
    "page.folder_membership_changed",
    "page.folder_acl_changed",
    "page.folder_agent_access_changed",
    "page.owner_transferred",
    "artifact.mooring_created",
    "artifact.mooring_committed",
    "artifact.sheet_read",
    "craft.agent_tool",
    "artifact.mooring_mandate_admitted",
    "artifact.mooring_mandate_revoked",
    "artifact.project_shared",
    "artifact.client_access_changed",
    "artifact.content_access_changed",
    "artifact.library_published",
    "artifact.library_pinned",
    "artifact.run_capability_withheld",
    "artifact.run_capability_lost",
    "craft.native_preview_shared",
    "artifact.orphaned_workbook_deleted",
    "artifact.private_output_published",
    "artifact.returned_to_private",
    "page.published",
    "page.link_revoked",
    "page.public_view",
    "page.webhook_issued",
    "page.webhook_revoked",
    "page.rule_held",
    "page.rule_approved",
    "page.agent_call_refused",
  ],
  // "other" is a catch-all — anything not matched above. We can't
  // expand it on the server side because we don't know what the
  // unmapped types might be. Muting "other" therefore stays
  // client-side: returns empty here so we don't accidentally exclude
  // every type.
  other: [],
}

/**
 * Given a set of muted groups, return the entry types to exclude
 * server-side. Empty result → no `exclude_entry_type` query param needed.
 *
 * "other" can't be reliably translated to a type list (its membership
 * is the complement of every TYPE_TO_GROUP entry, which would mean
 * sending an exclusion list of "everything we know about" — fragile and
 * misses any newly-added types). When "other" is muted, the caller
 * still has to apply the mute client-side via LogsPanel. That's the
 * existing path so behaviour doesn't regress.
 */
export function entryTypesForGroups(muted: ReadonlySet<EntryGroup>): string[] {
  if (muted.size === 0) return []
  const out: string[] = []
  for (const g of muted) {
    if (g === "other") continue
    out.push(...ENTRY_TYPES_BY_GROUP[g])
  }
  return out
}
