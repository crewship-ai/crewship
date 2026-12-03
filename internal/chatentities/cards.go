package chatentities

import "encoding/json"

// These are read projections, not independent proposal/decision state stores.
// Source readers own authorization and map authoritative state into this shape.
const CardSchemaVersion = 1
const MaxProposalItems = 20

type ProposalItem struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	CrewID      string  `json:"crew_id"`
	ProjectID   *string `json:"project_id"`
	AssigneeID  *string `json:"assignee_id"`
	Priority    string  `json:"priority"`
	Selected    bool    `json:"selected"`
}
type CreatedIssueRef struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
}
type ProposalOutcome struct {
	ReviewedVersion int64             `json:"reviewed_version"`
	ConfirmedBy     string            `json:"confirmed_by"`
	ConfirmedAt     string            `json:"confirmed_at"`
	Issues          []CreatedIssueRef `json:"issues"`
}
type ProposalCard struct {
	SchemaVersion  int              `json:"schema_version"`
	Version        int64            `json:"version"`
	Status         string           `json:"status"`
	Title          string           `json:"title"`
	Items          []ProposalItem   `json:"items"`
	ExpiresAt      string           `json:"expires_at"`
	AllowedActions []string         `json:"allowed_actions"`
	Outcome        *ProposalOutcome `json:"outcome"`
}

// Public commands carry intent/version only. Identity and provenance never
// come from these bodies. Mutations require an Idempotency-Key header.
type ProposalCreate struct {
	Title string         `json:"title"`
	Items []ProposalItem `json:"items"`
}
type ProposalEdit struct {
	ExpectedVersion int64          `json:"expected_version"`
	Title           string         `json:"title"`
	Items           []ProposalItem `json:"items"`
}
type ProposalConfirm struct {
	ProposalID      string `json:"proposal_id"`
	ReviewedVersion int64  `json:"reviewed_version"`
}
type ProposalDiscard struct {
	ExpectedVersion int64 `json:"expected_version"`
}
type DecisionAnswer struct {
	SourceID        string                     `json:"source_id"`
	ExpectedVersion string                     `json:"expected_version"`
	ActionID        string                     `json:"action_id,omitempty"`
	Action          string                     `json:"action"`
	Values          map[string]json.RawMessage `json:"values"`
}

// Version is opaque: an adapter may use an existing revision or a fingerprint
// of authoritative source state. Never create a second answer-version ledger.
type DecisionSource struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Version string `json:"version"`
}

// Description and Recommended are optional presentation hints from the source
// (an agent's ask_person options). They never change what an answer means.
type DecisionOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}
type DecisionField struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Label    string           `json:"label"`
	Required bool             `json:"required"`
	Options  []DecisionOption `json:"options,omitempty"`
	// AllowOther lets a choice field accept a free-text answer outside
	// Options ("Something else…"). Valid on choice fields only.
	AllowOther bool `json:"allow_other,omitempty"`
}
type DecisionWorkflowAction struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Approved bool   `json:"approved"`
}

type DecisionResolution struct {
	ActionID   string                     `json:"action_id,omitempty"`
	AnsweredBy string                     `json:"answered_by"`
	AnsweredAt string                     `json:"answered_at"`
	Values     map[string]json.RawMessage `json:"values"`
}
type DecisionCard struct {
	SchemaVersion   int                      `json:"schema_version"`
	Source          DecisionSource           `json:"source"`
	DecisionType    string                   `json:"decision_type"`
	Status          string                   `json:"status"`
	Title           string                   `json:"title"`
	WorkflowActions []DecisionWorkflowAction `json:"workflow_actions,omitempty"`
	Fields          []DecisionField          `json:"fields"`
	ExpiresAt       *string                  `json:"expires_at"`
	AllowedActions  []string                 `json:"allowed_actions"`
	Resolution      *DecisionResolution      `json:"resolution"`
	// InInbox is true only when the source also has an Inbox item this viewer
	// can see. A surface must not say "it is also in your Inbox" without it.
	InInbox bool `json:"in_inbox,omitempty"`
	// CanAlwaysAllow (K3) is true only when a standing approval rule covers
	// this decision, the viewer's role may record one, and the rule's own
	// offer conditions hold. AlwaysAllow then says where it applies and what
	// the recording call needs.
	CanAlwaysAllow bool                 `json:"can_always_allow,omitempty"`
	AlwaysAllow    *DecisionAlwaysAllow `json:"always_allow,omitempty"`
	// ActionSummary (K3) is what an approval lets the agent do, as a verb
	// phrase that completes "Allow <agent> to …?": "comment on CRE-12",
	// "answer in this chat". Empty when the source does not say.
	ActionSummary string `json:"action_summary,omitempty"`
	// Audience (K3) names who the action reaches: "Reply in this chat ·
	// 3 people". Empty when the source does not say.
	Audience string `json:"audience,omitempty"`
	// ActionPreview (K3) is the payload the action would send or write (a
	// comment body, an issue title, the call's arguments), redacted and
	// bounded. Never the person's own message.
	ActionPreview string `json:"action_preview,omitempty"`
}

// DecisionAlwaysAllow is a standing approval the viewer may record (K3).
// Today the only rule type is a routine gate's trust grant, recorded with
// POST /api/v1/workspaces/{workspace}/pipelines/{pipeline_slug}/trust
// {step_id, definition_hash, prior_approvals}.
type DecisionAlwaysAllow struct {
	// Kind is the rule type: "routine_gate".
	Kind string `json:"kind"`
	// ScopeLabel names the place: "Always allow in <ScopeLabel>".
	ScopeLabel     string `json:"scope_label"`
	PipelineSlug   string `json:"pipeline_slug"`
	StepID         string `json:"step_id"`
	DefinitionHash string `json:"definition_hash"`
	PriorApprovals int    `json:"prior_approvals"`
}
