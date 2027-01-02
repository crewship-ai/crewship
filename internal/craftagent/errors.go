package craftagent

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Reasons a call is refused: a closed list the agent, the CLI, the chat UI
// and the tests rely on. Each has one text and one recovery hint (reasonText).
const (
	// Gates.
	ReasonFeatureOff      = "feature_off"        // the application's agent tools are off (flag or policy)
	ReasonNotBound        = "not_bound"          // no such document for this run (never says more)
	ReasonSignIn          = "sign_in"            // the sign-in the message was sent with no longer holds
	ReasonConsent         = "refused_by_consent" // a write without "Allow agent edits" for this document
	ReasonConsentStale    = "consent_stale"      // the person changed it after allowing; ask again
	ReasonAgentPolicy     = "agent_policy"       // the workspace keeps this agent's crew out of documents
	ReasonQuestionVersion = "question_version"   // the person asked about a version that is no longer current
	// Catalog.
	ReasonUnknownTool = "unknown_tool" // not in this document's catalog
	ReasonNotSavable  = "not_savable"  // declared, but this engine/host/format cannot save it losslessly
	ReasonInvalid     = "invalid_params"
	ReasonTooLarge    = "too_large"
	// Coordination.
	ReasonVersionMoved  = "version_moved"    // the head is not base_version; read again
	ReasonHolderHuman   = "holder_human"     // the person holds the edit lease (lease hand-off apps)
	ReasonLeaseLost     = "lease_lost"       // the agent's lease expired or was taken over
	ReasonCalculating   = "calculating"      // the host is still calculating the document's formulas
	ReasonNotCalculated = "not_calculated"   // some formulas have no result; the person decides
	ReasonBusy          = "engine_busy"      // the engine queue is full; same request_id later
	ReasonInFlight      = "in_flight"        // the same request_id is still running
	ReasonRequestReused = "request_conflict" // request_id reused with different params
	// Result.
	ReasonEngine          = "engine_error"      // the engine failed; nothing saved
	ReasonLostFidelity    = "lost_fidelity"     // the save would lose something; nothing saved
	ReasonUncertain       = "outcome_uncertain" // transport lost; ask again with the SAME request_id
	ReasonCompare         = "compare_required"  // undo over later human edits: the person decides
	ReasonNotUndoable     = "not_undoable"
	ReasonProposal        = "proposal_required"     // only a proposal is allowed here
	ReasonConfirmPending  = "confirmation_pending"  // the person has not answered yet
	ReasonConfirmDeclined = "confirmation_declined" // the person said no
	ReasonConfirmInvalid  = "confirmation_invalid"  // unknown, expired, used, or for another call
	ReasonStorage         = "storage_full"
	// Creating a document.
	ReasonAppUnavailable = "app_unavailable" // the application is not installed, not on or not open to agents (detail.why)
	ReasonCreateDenied   = "create_denied"   // this run may not create for its person (detail.why)
	ReasonCreateLimit    = "create_limit"    // the run's or the workspace's limit is reached
	ReasonSource         = "source_file"     // the named file cannot start a document (detail.code)
	ReasonNameDocument   = "name_document"   // several documents: the call must name one with doc
)

// Retry says what the agent may do after a refusal.
type Retry string

const (
	RetryNever       Retry = "never"        // stop and tell the person
	RetryAfterRead   Retry = "after_read"   // read again, then a NEW request_id
	RetrySameRequest Retry = "same_request" // repeat the exact call, same request_id
	RetryAskPerson   Retry = "ask_person"   // the person must act first
	RetryFix         Retry = "fix_request"  // change the parameters
)

// Refusal is the one error shape of every layer.
type Refusal struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	Retry   Retry  `json:"retry"`
	// Detail is safe, content-free detail: the losses, the moved head …
	Detail any `json:"detail,omitempty"`
	// InputSchema is the refused tool's schema, with invalid_params, so that
	// the agent corrects the call without looking the tool up.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// MaxRefusalSchemaBytes bounds the schema an invalid_params refusal carries.
const MaxRefusalSchemaBytes = 8 << 10

// withSchema adds t's schema to an invalid_params refusal, and what of params
// does not fit it when the refusal does not say. Another refusal stays as it
// is, and a schema too long to repeat is left out.
func (r *Refusal) withSchema(t Tool, params json.RawMessage) *Refusal {
	if r == nil || r.Reason != ReasonInvalid || len(t.InputSchema) == 0 {
		return r
	}
	out := *r
	if out.Detail == nil {
		out.Detail = map[string]string{"problem": paramProblem(t.InputSchema, params)}
	}
	if len(t.InputSchema) > MaxRefusalSchemaBytes {
		return &out
	}
	out.InputSchema = t.InputSchema
	// A refusal that names the way on keeps its own hint.
	if out.Hint == reasonText[ReasonInvalid].hint {
		out.Hint = "Correct the parameters to match input_schema, given here. A change needs a new request_id."
	}
	return &out
}

func (r *Refusal) Error() string { return "craft agent tool refused: " + r.Reason }

type reasonInfo struct {
	status  int
	message string
	hint    string
	retry   Retry
}

// NotBoundHint is the same whether the document does not exist or is not this
// run's: it must never tell the agent which.
const NotBoundHint = "List the documents with craft_documents. If the one the person means is not there, tell them to open it in Artifacts, choose Share and give you Edit, then ask again. Never work on a copy of the file with another tool."

var reasonText = map[string]reasonInfo{
	ReasonFeatureOff:      {403, "Agent tools for this Craft application are turned off.", "Tell the person; an administrator can turn them on.", RetryNever},
	ReasonNotBound:        {404, "No such document is available to this run.", NotBoundHint, RetryNever},
	ReasonSignIn:          {403, "The person's sign-in changed since they sent this message, so nothing was read or changed.", "Tell the person their sign-in changed and ask them to send the message again: you can then go on with the same document. Do not ask them to share or attach it.", RetryNever},
	ReasonConsent:         {403, "The person has not allowed agent edits to this document.", "Ask the person to attach it with Allow agent edits turned on, or to give you Edit in Share, then send the message again.", RetryAskPerson},
	ReasonConsentStale:    {409, "The person changed the document after allowing your edits.", "Ask the person to allow your edits again.", RetryAskPerson},
	ReasonAgentPolicy:     {403, "This workspace does not let this agent change documents.", "Tell the person.", RetryNever},
	ReasonQuestionVersion: {409, "The person asked about a version of this document that is no longer the current one; nothing was read.", "Tell the person it changed and ask them to open it and ask again. Do not answer from another version.", RetryAskPerson},
	ReasonUnknownTool:     {404, "This document offers no such tool.", "Search the catalog with craft_tools.", RetryFix},
	ReasonNotSavable:      {422, "This change cannot be saved in this document's format without losing something.", "Tell the person what you wanted to change; do not work around it.", RetryNever},
	ReasonInvalid:         {400, "The parameters are not valid for this tool.", "Check the tool's input_schema with craft_tools.", RetryFix},
	ReasonTooLarge:        {413, "The request is too large.", "Split it into smaller calls.", RetryFix},
	ReasonVersionMoved:    {409, "The document changed since the version you read.", "Read it again, then send the change with the new base_version and a new request_id.", RetryAfterRead},
	ReasonHolderHuman:     {409, "The person is editing this document right now.", "Read the document again and send the change once more, with the current base_version and a NEW request_id; their editor is then asked to hand over again. If that is refused too, stop: tell the person they have changes that are not saved in the editor, and that you go on once they save them or press Stop editing.", RetryAskPerson},
	ReasonLeaseLost:       {409, "Your hold on the document ended; nothing was changed.", "Read it again, then send the change.", RetryAfterRead},
	ReasonCalculating:     {409, "Crewship is still calculating this document, so its totals are not known yet. Nothing was read or changed.", "Tell the person, then send the same call again in a minute. Do not calculate the totals yourself.", RetrySameRequest},
	ReasonNotCalculated:   {409, "Crewship could not calculate every formula in this document, so its totals could be wrong and an agent cannot change it. Nothing was changed.", "Tell the person, naming detail.cell when there is one. They can open the document to edit it themselves or to calculate it again.", RetryAskPerson},
	ReasonBusy:            {503, "The engine is busy; nothing was changed.", "Send the same call again shortly with the same request_id.", RetrySameRequest},
	ReasonInFlight:        {409, "This request is still running.", "Wait, then send the same call with the same request_id.", RetrySameRequest},
	ReasonRequestReused:   {409, "This request_id was used for a different change.", "Use a new request_id for a new change.", RetryFix},
	ReasonEngine:          {502, "The Craft engine could not complete the request; nothing was saved.", "Tell the person what failed.", RetryNever},
	ReasonLostFidelity:    {422, "Saving would lose part of the document, so nothing was saved.", "Tell the person which part; do not work around it.", RetryNever},
	ReasonUncertain:       {503, "The outcome is uncertain.", "Send the exact same call again with the same request_id; never a new one.", RetrySameRequest},
	ReasonCompare:         {409, "The person changed the document after the agent's version; undo needs their choice.", "Tell the person to compare the versions.", RetryAskPerson},
	ReasonNotUndoable:     {409, "This change cannot be undone automatically.", "Tell the person.", RetryNever},
	ReasonConfirmPending:  {409, "The person has not confirmed this change yet.", "Do not wait or repeat it: Crewship makes the change itself once the person confirms. craft_documents shows the answer.", RetryAskPerson},
	ReasonConfirmDeclined: {403, "The person declined this change.", "Do not repeat it; ask the person what they want instead.", RetryNever},
	ReasonConfirmInvalid:  {409, "This confirmation does not cover this call.", "Look in craft_documents first: Crewship makes a confirmed change itself. Otherwise call again without confirmation_id to ask anew; a confirmation is single use and covers exactly one tool, params and base_version.", RetryFix},
	ReasonProposal:        {403, "Only a proposal is allowed for this document.", "Describe the change for the person instead.", RetryAskPerson},
	ReasonAppUnavailable:  {409, "This application isn't available to agents here, so nothing was created.", "Tell the person which application it is and why (detail). An administrator can install it or turn it on.", RetryNever},
	ReasonCreateDenied:    {403, "This run can't create a document for the person.", "Tell the person why (detail.why): a document needs their own message in their private chat with you, their right to create, and a current sign-in; a question about a page changes nothing.", RetryNever},
	ReasonCreateLimit:     {429, "The limit of new documents is reached; nothing was created.", "Stop creating documents and tell the person what you made so far. For the run's limit a new message starts a new run.", RetryNever},
	ReasonSource:          {422, "This file can't start the document; nothing was created.", "Read detail.message. Use a file from your own output folder or /crew/shared/ that the application opens, or create an empty document.", RetryFix},
	ReasonNameDocument:    {409, "There are several documents in this chat.", "Pass doc with the page_id of the one you mean (detail.documents, or craft_documents).", RetryFix},
	ReasonStorage:         {507, "The server has no room to save; nothing was changed.", "Tell the person.", RetryNever},
}

// Refuse builds the refusal for reason with optional detail.
func Refuse(reason string, detail any) *Refusal {
	info, ok := reasonText[reason]
	if !ok {
		info = reasonText[ReasonEngine]
	}
	return &Refusal{Reason: reason, Message: info.message, Hint: info.hint, Retry: info.retry, Detail: detail}
}

// Refusef is Refuse for an error chain: errors.As finds the *Refusal.
func Refusef(reason string, format string, args ...any) error {
	r := Refuse(reason, nil)
	return fmt.Errorf("%w: "+format, append([]any{r}, args...)...)
}

// HTTPStatus is the host status of a refusal reason.
func HTTPStatus(reason string) int {
	if info, ok := reasonText[reason]; ok {
		return info.status
	}
	return 502
}

// Reasons lists every known reason, for tests and docs.
func Reasons() []string {
	out := make([]string, 0, len(reasonText))
	for r := range reasonText {
		out = append(out, r)
	}
	return out
}

// AsRefusal turns any error into a refusal; an unknown error is engine_error.
func AsRefusal(err error) *Refusal {
	if err == nil {
		return nil
	}
	var r *Refusal
	if errors.As(err, &r) {
		return r
	}
	return Refuse(ReasonEngine, nil)
}
