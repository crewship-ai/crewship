import { z } from "zod"

/** Zod schema for validating escalation records (agent-to-human requests for help). */
export const escalationSchema = z.object({
  id: z.string(),
  type: z.enum(["TEXT", "CREDENTIAL", "LINK"]).default("TEXT"),
  from_name: z.string(),
  from_slug: z.string(),
  reason: z.string(),
  context: z.string().nullable(),
  metadata: z.string().nullable(),
  peer_conversation_id: z.string().nullable(),
  status: z.enum(["PENDING", "RESOLVED"]),
  resolution: z.string().nullable(),
  action: z.enum(["approve", "reject", "redirect"]).nullable().default("approve"),
  redirect_to: z.string().nullable().default(null),
  resolved_by: z.string().nullable(),
  resolved_at: z.string().nullable(),
  created_at: z.string(),
  // Links an agent-proposed CREDENTIAL escalation to the PENDING_APPROVAL
  // credential already in the vault. Non-null ⇒ Approve activates it (the
  // human does not need to supply the secret).
  credential_id: z.string().nullable().default(null),
  // The linked credential's status (#2376). REQUESTED ⇒ the agent is ASKING
  // for a value: the card collects it (masked) and posts it to /supply.
  // PENDING_APPROVAL ⇒ the agent PROPOSED a value: Approve activates it.
  // Absent on a pre-#2376 server and on a free-text ask, which is supplied
  // by naming the credential.
  credential_status: z.string().nullable().optional().default(null),
  // Four-eyes, as it will be applied to THIS escalation (#1559). The server
  // decides it at resolve time from two inputs the console could not see — the
  // workspace require_second_approver toggle and the tier of the linked
  // credential, which forces the rule on the top tier whatever the toggle says.
  // `required` is the answer; the two flags are the reason, and they are
  // independent (a workspace can require it where the tier would have anyway).
  // Defaulted so a pre-#1559 server degrades to "say nothing", not to a claim.
  second_approver_required: z.boolean().default(false),
  second_approver_by_workspace: z.boolean().default(false),
  second_approver_by_tier: z.boolean().default(false),
  second_approver_owner_unknown: z.boolean().default(false),
  second_approver_requester_unknown: z.boolean().default(false),
  /** The linked credential's tier, e.g. "L4 · critical". Null when there is none. */
  security_level_label: z.string().nullable().default(null),
})

/** Structured evidence attached to an escalation, providing context about what the agent was doing. */
export interface EvidencePack {
  task_title?: string
  task_id?: string
  agent_slug?: string
  agent_actions?: string[]
  error?: string
  relevant_files?: string[]
  confidence?: number
  suggested_action?: string
}

const EVIDENCE_PACK_KEYS = [
  "task_title", "task_id", "agent_slug", "agent_actions",
  "error", "relevant_files", "confidence", "suggested_action",
] as const

/**
 * Parse escalation metadata JSON into a structured EvidencePack.
 * Returns null if metadata is absent, not valid JSON, or does not contain recognized evidence keys.
 */
export function parseEvidencePack(metadata: string | null): EvidencePack | null {
  if (!metadata) return null
  try {
    const parsed = JSON.parse(metadata)
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null
    // Detect evidence pack by key presence (not truthiness — confidence: 0 is valid).
    const hasKey = EVIDENCE_PACK_KEYS.some((key) => key in (parsed as Record<string, unknown>))
    return hasKey ? (parsed as EvidencePack) : null
  } catch {
    return null
  }
}

/** An escalation raised by an agent requesting human intervention (text input, credential, or link). */
export type Escalation = z.infer<typeof escalationSchema>
