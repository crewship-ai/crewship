// Schedule artifact access — whether a schedule's fires reach their agents'
// standing artifacts now (#5339, owner decision for #5356). The server
// computes artifact_access / stopped_reason with the same standing check every
// fire runs; this only turns them into a pill and a sentence. A
// person-standing reason reaches the browser only for the schedule's creator
// and workspace admins; everyone else gets creator_not_in_good_standing.

export interface ScheduleArtifactAccessInput {
  artifact_access?: string
  stopped_reason?: string
}

export interface ScheduleArtifactAccess {
  label: string
  reason: string
}

// Changing a schedule is the OWNER/ADMIN tier (PATCH is roleManage), so a
// restore is an administrator adopting the schedule as its new creator. A
// MANAGER, its creator included, can only create a new one (#5411).
const restore = "A workspace OWNER or ADMIN in good standing restores it by changing what it runs (its time, inputs or routine), and becomes its creator. A MANAGER cannot change it, but can create a new schedule."

// A routine an agent authored reaches nothing whoever schedules it; only
// pointing the schedule at a person's routine helps.
const agentRoutine = "It runs a routine an agent authored, which never reaches artifacts. Pointing it at a routine a person authored restores it."

// Nobody can vouch for a script's file: it changes without the routine.
const scriptRoutine = "The routine, or one it calls, has a script step, and the script's file can change after the schedule was saved. Start the routine yourself, which also vouches for the script's file as it is then, or schedule one without a script step."

const reasons: Record<string, string> = {
  creator_access_revoked: "Its creator's access was revoked (sessions revoked, suspended or password recovered) after they saved it.",
  creator_suspended: "Its creator is suspended.",
  creator_not_member: "Its creator is no longer a member of this workspace (or left and rejoined).",
  creator_role: "Its creator's role can no longer create schedules.",
  creator_restricted: "Its creator is now a restricted member.",
  agent_created: "An agent created or last changed it, and an agent cannot vouch for a schedule.",
  creator_unknown: "It was saved before its creator was recorded.",
  creator_not_in_good_standing: "Its creator is no longer in good standing.",
  changed_since_saved: "The routine it runs, an agent in its steps or a routine it calls changed after the schedule was saved, or the schedule was saved before this was recorded.",
}

// The schedule set on an agent itself: whoever may change the agent restores it.
const restoreAgent = "Someone who may change this agent restores it by saving the schedule again, and then vouches for it. The agent reaches only what that person may open."

/** The same for the schedule set on an agent itself. */
export function agentScheduleArtifactAccess(a: { schedule_artifact_access?: string; schedule_stopped_reason?: string }): ScheduleArtifactAccess | null {
  if (a.schedule_artifact_access !== "stopped") return null
  if (a.schedule_stopped_reason === "changed_since_saved") {
    return { label: "artifact access stopped", reason: `Runs start, but reach no artifacts. The agent's instructions, model, tools, skills or persona changed after the schedule was saved. ${restoreAgent}` }
  }
  const known = a.schedule_stopped_reason && a.schedule_stopped_reason !== "creator_unknown" && reasons[a.schedule_stopped_reason]
  const why = known || "Nobody is recorded as having saved it: it is older than that record, or an agent changed it last."
  return { label: "artifact access stopped", reason: `Runs start, but reach no artifacts. ${why} ${restoreAgent}` }
}

/** null while artifact access is active, or when the server reports none (flag off). */
export function scheduleArtifactAccess(s: ScheduleArtifactAccessInput): ScheduleArtifactAccess | null {
  if (s.artifact_access !== "stopped") return null
  if (s.stopped_reason === "routine_agent_authored") {
    return { label: "artifact access stopped", reason: `Runs start, but reach no artifacts. ${agentRoutine}` }
  }
  if (s.stopped_reason === "routine_runs_script") {
    return { label: "artifact access stopped", reason: `Runs start, but reach no artifacts. ${scriptRoutine}` }
  }
  const why = (s.stopped_reason && reasons[s.stopped_reason]) || "Its creator no longer vouches for it."
  return { label: "artifact access stopped", reason: `Runs start, but reach no artifacts. ${why} ${restore}` }
}

/** The same for runs started with an agent's current webhook secret. */
export function agentWebhookArtifactAccess(a: { webhook_artifact_access?: string; webhook_stopped_reason?: string }): string | null {
  if (a.webhook_artifact_access !== "stopped") return null
  const why = a.webhook_stopped_reason === "changed_since_saved"
    ? "The agent changed after somebody vouched for its webhook secret."
    : "Nobody in good standing vouches for the webhook secret."
  return `Webhook runs start, but reach no artifacts. ${why} Someone who may rotate the secret restores it by confirming the secret, and then vouches for it. The secret stays the same.`
}
