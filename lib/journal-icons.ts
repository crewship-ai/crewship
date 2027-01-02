// Map every JournalEntryType to a lucide icon. Used by the journal
// entry card to give each row a visual hint about *what kind* of event
// it is, alongside the textual entry_type badge.
//
// Keep this file mirrored with internal/journal/types.go EntryType
// constants and lib/types/journal.ts JOURNAL_ENTRY_TYPES — when a new
// type lands on the backend, add an icon here. Unknown types fall back
// to a neutral icon at render time.

import {
  Activity,
  AlertTriangle,
  Ban,
  BookmarkCheck,
  Bot,
  Boxes,
  Brain,
  Briefcase,
  CheckCircle,
  Eye,
  FilePen,
  Folder,
  FolderInput,
  FolderKey,
  FilePlus,
  FileX,
  Gauge,
  KeyRound,
  Search,
  SkipForward,
  Trash2,
  Archive,
  ArchiveRestore,
  UserMinus,
  ClipboardCheck,
  ClipboardList,
  ClipboardX,
  Clock,
  Database,
  DollarSign,
  FileSignature,
  Flag,
  GitFork,
  Globe,
  Hammer,
  Wrench,
  Hash,
  LayoutTemplate,
  Megaphone,
  MessageSquare,
  MessageSquareWarning,
  Microscope,
  Network,
  PackageOpen,
  Inbox,
  Play,
  PlugZap,
  RotateCcw,
  ScrollText,
  Lock,
  LockOpen,
  ShieldAlert,
  ShieldCheck,
  ShieldOff,
  Sparkles,
  Terminal,
  TrendingDown,
  Unplug,
  UserCheck,
  UserPlus,
  Wand2,
  Webhook,
  XCircle,
  Zap,
  type LucideIcon,
} from "lucide-react"

import type { JournalEntryType } from "@/lib/types/journal"

// Indexed Record so the compiler complains if a new EntryType is added
// to lib/types/journal.ts but forgotten here. Missing keys fall through
// to the unknown-type fallback in iconForEntryType.
export const JOURNAL_ENTRY_ICONS: Partial<Record<JournalEntryType, LucideIcon>> = {
  // Communication
  "peer.conversation": MessageSquare,
  "peer.escalation": MessageSquareWarning,
  "message.broadcast": Megaphone,
  "agent.mentioned": Hash,

  // Mission / task
  "mission.status_change": Flag,
  "mission.created": ClipboardList,
  "mission.assigned": UserPlus,
  "mission.comment": ClipboardList,
  "assignment.created": ClipboardList,
  "assignment.running": Play,
  "assignment.completed": ClipboardCheck,
  "assignment.failed": ClipboardX,
  "assignment.refused": Ban,
  "assignment.cancelled": Ban,
  "assignment.hard_stopped": Ban,
  "crew.action": Briefcase,
  "task.delegated": UserCheck,

  // Runs
  "run.started": Play,
  "run.completed": CheckCircle,
  "run.failed": XCircle,
  "run.cancelled": Ban,
  "run.recovered_stop": Ban,
  "run.timeout": AlertTriangle,

  // Durable work ledger — the dispatch decision under a run. Accept and
  // claim are the happy path; the other two are the states an operator has
  // to act on, so they carry the warning shapes.
  "work.accepted": Inbox,
  "work.claimed": Play,
  "work.needs_reconciliation": AlertTriangle,
  "work.lease_lost": Unplug,

  // Security
  "keeper.request": ShieldAlert,
  "keeper.decision": ShieldCheck,
  "guardrail.input_blocked": ShieldOff,
  "guardrail.output_blocked": ShieldOff,
  "approval.requested": Hammer,
  "approval.granted": CheckCircle,
  "approval.denied": XCircle,
  "approval.timeout": Clock,
  "approval.cancelled": Ban,
  "approval.source_retired": ShieldCheck,
  "escalation.source_classified": ShieldCheck,
  // A standing grant and its withdrawal. ShieldCheck is the one-off keeper
  // decision's icon and these are the durable form of the same idea; Ban is
  // the withdrawal, matching approval.cancelled, because both mean a decision
  // stopped applying rather than that something was refused.
  "approval.trust_granted": ShieldCheck,
  "approval.trust_revoked": Ban,

  // Cost
  "llm.call": Sparkles,
  "llm.cache_hit": BookmarkCheck,
  "cost.incurred": DollarSign,
  "budget.exceeded": TrendingDown,
  "budget.warning": AlertTriangle,

  // Memory
  "memory.updated": Brain,
  "memory.consolidated": Database,
  "summary.generated": Wand2,

  // Observability (Crow's Nest)
  "exec.command": Terminal,
  "exec.output_chunk": ScrollText,
  "network.port_opened": PlugZap,
  "network.port_closed": Unplug,
  "network.egress": Globe,
  "file.written": PackageOpen,
  "container.metrics": Activity,
  "container.snapshot": ClipboardCheck,

  // Presence
  "agent.status_change": Network,

  // Checkpointing
  "checkpoint.created": Flag,
  "checkpoint.restored": RotateCcw,
  "fork.created": GitFork,
  "backup.chain_resigned": FileSignature,

  // Hooks
  "hook.fired": Zap,
  "hook.blocked": ShieldOff,
  "hook.dispatch_error": AlertTriangle,

  // Eval
  "eval.run_started": Microscope,
  "eval.metric": Activity,
  "eval.regression_detected": TrendingDown,

  // System
  "system.compaction": RotateCcw,
  "system.migration": Database,
  "system.hook_toggled": Zap,
  "system.consolidation_triggered": Wand2,
  "system.consolidation_completed": CheckCircle,

  // Outbound notifications. All three share the Webhook glyph on purpose:
  // the thing worth spotting at a glance is "something left this instance
  // and went somewhere else", and the row's tone (success / error / warn)
  // carries whether it landed. A distinct icon per outcome would make the
  // three read as three unrelated kinds of event.
  "notification.delivered": Webhook,
  "notification.failed": Webhook,
  "notification.dropped": Webhook,

  // ── Routine engine ────────────────────────────────────────────────
  // Deliberately the same glyphs as the run.* family above. A reader
  // scanning the feed is asking "did this work", not "which engine ran
  // it", and giving the pipeline engine its own vocabulary would make
  // one product concept read as two.
  "pipeline.published": CheckCircle,
  "pipeline.run.started": Play,
  "pipeline.run.completed": CheckCircle,
  "pipeline.run.failed": XCircle,
  "pipeline.step.started": Play,
  "pipeline.step.completed": CheckCircle,
  "pipeline.step.failed": XCircle,
  "pipeline.step.validation_failed": ClipboardX,
  "pipeline.step.skipped": SkipForward,
  "pipeline.step.retrying": RotateCcw,
  "pipeline.step.container_ready": Boxes,
  "pipeline.step.agent_wait": Clock,
  "pipeline.dry_run": Microscope,
  "pipeline.schedule.circuit_breaker_tripped": ShieldAlert,
  "pipeline.schedule.missed_occurrences": Clock,
  "pipeline.runs_swept": Trash2,
  // The fire never became a run at all — a genuine failure, not a policy
  // refusal, so it takes the same XCircle glyph as pipeline.run.failed
  // rather than the ShieldAlert used for throttle/depth-cap refusals.
  "pipeline.webhook.fire_failed": XCircle,

  // ── Automation ────────────────────────────────────────────────────
  // Both are a rule being REFUSED, and the distinction matters: one is
  // "too often" (raise the cap or debounce it), the other is "too deep"
  // (you have built a cycle). One glyph for both would hide which.
  "automation.throttled": Gauge,
  "automation.depth_exceeded": ShieldAlert,
  // A matched rule that could not park its deferred run — an infra
  // failure, not a refusal, so it shares XCircle with the other .failed
  // outcomes rather than the ShieldAlert refusals above.
  "automation.enqueue_failed": XCircle,

  // ── Chat ──────────────────────────────────────────────────────────
  "chat.user_message": MessageSquare,
  "chat.agent_response": Bot,
  "conversation.compacted": RotateCcw,

  // ── Provisioning ──────────────────────────────────────────────────
  "provisioning.queued": Clock,
  "provisioning.building": Hammer,
  "provisioning.step": Hammer,
  "provisioning.complete": CheckCircle,
  "provisioning.failed": XCircle,
  "provisioning.build_failed": XCircle,
  "sidecar.stale": AlertTriangle,
  "sidecar.recreated": CheckCircle,
  "image.stale": AlertTriangle,

  // ── Credentials ───────────────────────────────────────────────────
  "credential.revealed": Eye,
  "credential.lease_issued": KeyRound,
  "credential.reveal_policy_changed": ShieldCheck,
  "credential.sensitivity_lowered": ShieldAlert,
  "credential.auto_assign_failed": XCircle,
  "credential.auto_assign_empty": Ban,

  // ── Skills ────────────────────────────────────────────────────────
  "skill.imported": PackageOpen,
  "skill.deleted": Trash2,
  "skill.locked": Lock,
  "skill.unlocked": LockOpen,
  "skill.write_blocked": ShieldAlert,
  "skill.archived": Archive,
  "skill.restored": ArchiveRestore,
  "skill.assigned": UserPlus,
  "skill.unassigned": UserMinus,
  "skill.invoked": Sparkles,

  // ── Audit ─────────────────────────────────────────────────────────
  // Four distinct ACTIONS, unlike the notification family above, which
  // is one action with three outcomes. Created and deleted are opposites
  // and must not share a glyph.
  "audit.entity_created": FilePlus,
  "audit.entity_updated": FilePen,
  "audit.entity_deleted": FileX,
  "audit.entity_restored": RotateCcw,
  "invitation.created": UserPlus,
  "invitation.reissued": RotateCcw,
  "invitation.revoked": UserMinus,
  "invitation.accepted": UserCheck,
  "member.access_changed": ShieldCheck,
  "member.owner_created": ShieldCheck,
  "member.capabilities_changed": ShieldCheck,
  "member.added": ShieldCheck,
  "crew.member_changed": ShieldCheck,
  "member.role_changed": ShieldCheck,
  "member.removed": UserMinus,
  "workspace.deleted": FileX,

  // ── Memory ────────────────────────────────────────────────────────
  "memory.searched": Search,
  "memory.write_rejected": Ban,
  "memory.write_verifier_blocked": ShieldOff,
  "memory.consolidation_proposed": Wand2,
  "memory.versions_swept": Trash2,
  "memory.config_updated": Database,
  "memory.skill_proposed": Sparkles,
  "memory.skill_approved": CheckCircle,
  "memory.skill_rejected": XCircle,

  // ── Agent ─────────────────────────────────────────────────────────
  // The session-init row is read for one thing above all — which MCP servers
  // plugged in, and which were skipped — so it takes the plug glyph rather
  // than a generic run icon. Severity, not the icon, says whether any were.
  "run.session_init": PlugZap,
  "run.mcp_environment": PlugZap,
  "run.agent_span": Activity,
  "agent.error": AlertTriangle,
  "agent.caller_unproven": Ban,

  // ── Pages ─────────────────────────────────────────────────────────
  // Same glyph CONCEPT_ICON.pages uses (lib/concept-icons.ts) for a panel
  // successfully pushed to; denial and grant changes get their own faces
  // so a scan of the feed can tell "data arrived" from "access changed".
  "page.panel.updated": LayoutTemplate,
  "page.produce_denied": ShieldOff,
  "page.grant_added": UserPlus,
  "page.grant_removed": UserMinus,
  // Folders (#2527): the folder itself, and a page moving in or out of one.
  "page.folder_changed": Folder,
  "page.folder_membership_changed": FolderInput,
  // Folder permissions (#2533): who a folder is shared with changed.
  "page.folder_acl_changed": FolderKey,
  "page.folder_agent_access_changed": FolderKey,
  // Freshness (§4) reads as a clock going quiet and a clock catching up; a
  // wake gate (§5) is the one entry here that means an agent was started.
  "page.panel.stale": Clock,
  "page.panel.recovered": CheckCircle,
  "page.wake.fired": Zap,
  // A human pressed a button on a page and a routine was enqueued (§8b.2).
  "page.action.dispatched": Play,
  // The page's arrangement changed — the event a `refresh: on:panels-changed`
  // panel runs its producer on.
  "page.spec.changed": LayoutTemplate,
  // Reach beyond the workspace: a public link, someone using it, and a
  // webhook credential that writes a panel from outside the product.
  // Publishing and revoking are opposites, so they do not share a glyph.
  "artifact.mooring_created": FilePlus,
  "artifact.mooring_committed": FilePen,
  "artifact.sheet_read": Eye,
  "craft.agent_tool": Wrench,
  "artifact.mooring_mandate_admitted": KeyRound,
  "artifact.mooring_mandate_revoked": Ban,
  "artifact.project_shared": Globe,
  "artifact.client_access_changed": KeyRound,
  "artifact.content_access_changed": KeyRound,
  "artifact.library_published": Globe,
  "artifact.library_pinned": FilePen,
  "artifact.run_capability_withheld": Ban,
  "artifact.run_capability_lost": Ban,
  "craft.native_preview_shared": Eye,
  "artifact.orphaned_workbook_deleted": Trash2,
  "artifact.private_output_published": Globe,
  "artifact.returned_to_private": Lock,
  "page.published": Globe,
  "page.link_revoked": Ban,
  "page.public_view": Eye,
  "page.webhook_issued": Webhook,
  "page.webhook_revoked": Ban,
  "page.rule_held": Ban,
  "page.rule_approved": ShieldCheck,
  "page.agent_call_refused": Ban,
  "page.owner_transferred": UserCheck,

  // ── Workspace plumbing ────────────────────────────────────────────
  "onboarding.proposal_applied": Wand2,
  "policy.changed": ShieldCheck,
  "queue.sweeper_pumped": Zap,
  "memory.priority_changed": BookmarkCheck,
  // Keeper's rolling-reward window retuning itself, and an operator
  // wiping the evidence it tuned against.
  "keeper.rule_auto_tuned": Wand2,
  "approval.auto_tuning_reset": Trash2,
}

/**
 * Return the lucide icon for an entry type, falling back to a neutral
 * icon for unknown types so new backend events don't break the UI.
 */
export function iconForEntryType(entryType: string): LucideIcon {
  return (JOURNAL_ENTRY_ICONS[entryType as JournalEntryType] ?? Activity) as LucideIcon
}
