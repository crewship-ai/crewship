package journal

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// KeeperTools are the names that say which built-in tool was used. Any other
// name comes from the outside.
var KeeperTools = []string{"Bash", "Edit", "Glob", "Grep", "MultiEdit", "NotebookEdit", "Read", "TodoWrite", "ToolSearch", "WebFetch", "WebSearch", "Write"}

// keeperRulings are the values of a decision.
var keeperRulings = []string{"ALLOW", "WARN", "ESCALATE", "DENY", "PENDING", "allow", "warn", "escalate", "deny"}

// keeperEntryFields are the values of an entry of the Keeper that the host set.
// The words of an agent, a model or a person are in none of them. A field that
// is not listed stays in the database.
var keeperEntryFields = []string{
	"request_id", "request_type", "credential_id", "security_level", "risk_score", "exit_code", "policy_decision", "source",
	"agent_id", "crew_id", "from_slug", "approval_request_id", "approved_by_user_id",
	"rule", "action", "escalation_type", "forced_by", "initiator_user_id", "recipients", "test",
	"enabled", "enabled_source", "endpoint", "endpoint_source", "model", "model_source",
	"judge_profile", "judge_profile_name", "judge_profile_source", "overridden", "slots",
	"security_contact_user_id", "deny_notify_min_risk", "watch_preset_count", "watch_spec_len", "require_second_approver",
	"auto_lease_seconds", "behavior_sample_every", "gov_model_provider", "gov_model_id", "gov_model_has_cred",
	"changes", "targets", "all",
}

// keeperSettingSummaries are the summaries about a setting of the Keeper.
var keeperSettingSummaries = []string{
	"keeper watchdog governance updated",
	"keeper watchdog governance updated by an instance administrator",
	"keeper instance judge configuration updated",
	"keeper instance judge configuration reset to the server default",
	"keeper evaluator model updated",
	"keeper evaluator models reset to the server defaults",
	"every keeper evaluator pointed at the local instance judge",
	"keeper test finding sent to verify inbox routing",
}

const (
	keeperSlotReset   = "keeper evaluator model reset to the server default: "
	keeperSelfApprove = "blocked self-approval: "
	keeperResolved    = "credential escalation resolved as "
	keeperSampled     = "behavior monitor sampled "
	keeperAskRefused  = "keeper denied credential ask "
	keeperDegraded    = "governance model degraded to the default local judge"
)

// KeeperFacts returns an entry of the Keeper with what the host recorded: who
// asked for which credential, how risky it was judged and what was decided. What
// an agent wrote, a judge answered or a person noted can repeat any chat, and the
// entry does not say which one, so no role is shown to have a right to it. The
// stored entry stays as it is, and so does any other entry.
func KeeperFacts(e Entry) Entry {
	if e.Type != EntryKeeperRequest && e.Type != EntryKeeperDecision {
		return e
	}
	e.Summary = keeperSummary(e)
	if e.Payload == nil {
		return e
	}
	facts := make(map[string]any, len(e.Payload))
	for _, field := range keeperEntryFields {
		if v, ok := e.Payload[field]; ok {
			facts[field] = v
		}
	}
	// A credential that does not exist yet has the name the agent gave it.
	if id, _ := e.Payload["credential_id"].(string); id != "" {
		if name, ok := e.Payload["credential_name"]; ok {
			facts["credential_name"] = name
		}
	}
	for field, known := range map[string][]string{"tool": KeeperTools, "decision": keeperRulings} {
		if v, _ := e.Payload[field].(string); slices.Contains(known, v) {
			facts[field] = v
		}
	}
	e.Payload = facts
	return e
}

// keeperSummary keeps a summary made of names and values and makes the others
// anew. keeperSummaryShownSQL says the same about a stored entry.
func keeperSummary(e Entry) string {
	text := func(field string) string { v, _ := e.Payload[field].(string); return v }
	credential := ""
	if text("credential_id") != "" {
		credential = text("credential_name")
	}
	if e.Type == EntryKeeperRequest {
		if credential != "" && strings.HasSuffix(e.Summary, " requested credential "+credential) {
			return e.Summary
		}
		return "An agent requested a credential."
	}
	decision := text("decision")
	if !slices.Contains(keeperRulings, decision) {
		decision = ""
	}
	if credential != "" && decision != "" && strings.HasSuffix(e.Summary, fmt.Sprintf(" (risk %v)", e.Payload["risk_score"])) &&
		(strings.HasPrefix(e.Summary, "keeper "+decision+" credential "+credential+" for ") ||
			strings.HasPrefix(e.Summary, "keeper "+decision+" command with credential "+credential+" for ")) {
		return e.Summary
	}
	switch {
	case slices.Contains(keeperSettingSummaries, e.Summary),
		strings.HasPrefix(e.Summary, keeperSlotReset) && e.ActorType == ActorUser,
		strings.HasPrefix(e.Summary, keeperSelfApprove) && e.ActorType == ActorUser:
		return e.Summary
	case strings.HasPrefix(e.Summary, keeperResolved) && decision != "":
		return keeperResolved + decision + " for agent " + e.AgentID
	case strings.HasPrefix(e.Summary, keeperSampled) && decision != "":
		tool := text("tool")
		if !slices.Contains(KeeperTools, tool) {
			tool = "a tool"
		}
		return keeperSampled + decision + " on " + tool
	case strings.HasPrefix(e.Summary, keeperAskRefused) && text("from_slug") != "":
		return "keeper denied a credential ask from " + text("from_slug")
	case strings.HasPrefix(e.Summary, keeperDegraded):
		return keeperDegraded
	}
	return "The Keeper recorded a decision."
}

func keeperQuoted(values []string) string { return "'" + strings.Join(values, "','") + "'" }

// keeperSummaryShownSQL is true for a stored entry j of the Keeper whose summary
// is shown as it is, so a search may match it. It is never NULL.
var keeperSummaryShownSQL = func() string {
	field := func(name string) string {
		return `COALESCE(json_extract(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END,'$.` + name + `'),'')`
	}
	starts := func(text string) string { return `substr(j.summary,1,length(` + text + `))=` + text }
	ends := func(text string) string { return `substr(j.summary,-length(` + text + `))=` + text }
	decided := field("decision") + ` IN (` + keeperQuoted(keeperRulings) + `)`
	named := field("credential_id") + `<>'' AND ` + field("credential_name") + `<>''`
	about := func(what string) string {
		return starts(`'keeper '||` + field("decision") + `||'` + what + `'||` + field("credential_name") + `||' for '`)
	}
	return `COALESCE(CASE WHEN j.entry_type='keeper.request' THEN ` + named + ` AND ` + ends(`' requested credential '||`+field("credential_name")) + `
 ELSE (` + named + ` AND ` + decided + ` AND ` + ends(`' (risk '||`+field("risk_score")+`||')'`) + ` AND (` + about(" credential ") + ` OR ` + about(" command with credential ") + `))
  OR j.summary IN (` + keeperQuoted(keeperSettingSummaries) + `)
  OR (j.actor_type='user' AND (` + starts("'"+keeperSlotReset+"'") + ` OR ` + starts("'"+keeperSelfApprove+"'") + `))
  OR (` + decided + ` AND j.summary='` + keeperResolved + `'||` + field("decision") + `||' for agent '||COALESCE(j.agent_id,''))
  OR (` + decided + ` AND ` + field("tool") + ` IN (` + keeperQuoted(KeeperTools) + `) AND j.summary='` + keeperSampled + `'||` + field("decision") + `||' on '||` + field("tool") + `) END,0)`
}()

// KeeperSummary is the summary of a stored entry as ReadableEntry shows it.
func KeeperSummary(entryType, summary, payload, agentID, actorType string) string {
	e := Entry{Type: EntryType(entryType), Summary: summary, AgentID: agentID, ActorType: ActorType(actorType)}
	if e.Type == EntryKeeperRequest || e.Type == EntryKeeperDecision || e.Type == EntryApprovalTimeout {
		_ = json.Unmarshal([]byte(payload), &e.Payload)
	}
	return ReadableEntry(e).Summary
}
