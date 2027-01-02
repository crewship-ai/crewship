package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/memory"
)

type actionRun struct {
	ID, Status, Output string
	Pipeline           string            `json:"pipeline_id" yaml:"pipeline_id"`
	Hash               string            `json:"definition_hash" yaml:"definition_hash"`
	Key                string            `json:"idempotency_key" yaml:"idempotency_key"`
	Steps              map[string]string `json:"step_outputs" yaml:"step_outputs"`
}

// Every sample has a private routine. Recover the server's receipt before
// reserving an invocation, including runs which failed after a side effect.
func (p inboxProducer) actionRun(ctx context.Context, slug, id, hash string) (actionRun, error) {
	var run actionRun
	key := "full-inbox-v1-" + slug
	var entries []struct {
		Run      string `json:"run_id" yaml:"run_id"`
		Pipeline string `json:"pipeline_id" yaml:"pipeline_id"`
	}
	path := p.root + "/pipelines/" + slug
	if err := opsRequest(p.c, "GET", path+"/runs", nil, &entries); err != nil {
		return run, err
	}
	rid := ""
	for _, e := range entries {
		if e.Pipeline != id || e.Run == "" {
			continue
		}
		if rid != "" && rid != e.Run {
			return run, errors.New("multiple runs in dedicated inbox routine")
		}
		rid = e.Run
	}
	if rid == "" {
		if err := reserveDatasetFile(filepath.Join(p.dir, "inbox-action-"+id), nil); err != nil {
			return run, errors.New("inbox sample submission already reserved or unavailable")
		}
		var receipt struct {
			Run string `json:"run_id" yaml:"run_id"`
		}
		if err := opsRequest(p.c.WithHeader("Prefer", "respond-async").WithHeader("Idempotency-Key", key), "POST", path+"/run", map[string]string{"expected_definition_hash": hash}, &receipt); err != nil {
			return run, err
		}
		rid = receipt.Run
	}
	if rid == "" {
		return run, errors.New("missing inbox run receipt")
	}
	for {
		if err := opsRequest(p.c, "GET", p.root+"/pipeline-runs/"+url.PathEscape(rid), nil, &run); err != nil {
			return run, err
		}
		if run.ID != rid || run.Pipeline != id || run.Key != key || run.Hash != hash {
			return run, errors.New("inbox run identity or definition mismatch")
		}
		switch strings.ToLower(run.Status) {
		case "completed":
			return run, nil
		case "pending", "running", "queued", "in_progress":
		default:
			return run, errors.New("inbox producer run did not complete")
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

type actionItem struct {
	ID, Kind, State, Title string
	Source                 string `json:"source_id" yaml:"source_id"`
	Body                   string `json:"body_md" yaml:"body_md"`
	Workspace              string `json:"workspace_id" yaml:"workspace_id"`
	Payload                map[string]any
}

func (p inboxProducer) findAction(kind string, match func(actionItem) bool) (actionItem, error) {
	var found actionItem
	seen := map[string]bool{}
	cursor := ""
	for {
		var page struct {
			Rows []actionItem
			Next string `json:"next_cursor" yaml:"next_cursor"`
			More bool   `json:"has_more" yaml:"has_more"`
		}
		if err := opsRequest(p.c, "GET", "/api/v1/inbox?state=all&limit=500&kind="+url.QueryEscape(kind)+"&cursor="+url.QueryEscape(cursor), nil, &page); err != nil {
			return found, err
		}
		for _, r := range page.Rows {
			if r.ID != "" && r.Kind == kind && r.Workspace == p.ws && r.Source != "" && match(r) {
				if found.ID != "" {
					return found, errors.New("ambiguous inbox sample")
				}
				found = r
			}
		}
		if !page.More {
			return found, nil
		}
		if page.Next == "" || seen[page.Next] {
			return found, errors.New("inbox cursor did not advance")
		}
		cursor = page.Next
		seen[cursor] = true
	}
}

func (p inboxProducer) actionExample(ctx context.Context, kind, copy string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox." + kind + "." + copy}
	story := storyFor(kind, copy)
	slug := story.Slug()
	inboxKind := "escalation"
	step := map[string]any{"id": "sample"}
	def := map[string]any{"name": slug, "dsl_version": "1.0", "steps": []any{step}}
	body := map[string]any{"slug": slug, "name": story.Name, "description": producerMarker, "author_crew_id": p.crew, "skip_test_gate": true, "definition": def}
	switch kind {
	case "skill_proposal", "artifact_creation_held", "autonomy_hold", "credential_approval":
		return p.agentAction(ctx, kind, copy, story)
	case "gate.tool_call":
		return p.toolGate(ctx, copy)
	case "issue_ready":
		return p.issueReview(ctx, copy, story)
	case "hire":
		return p.hireExample(copy, story)
	case "routine_proposal":
		def["agentless"] = true
		step["type"] = "code"
		step["code"] = map[string]string{"runtime": "expr", "code": "1+1"}
	case "routine_update":
		inboxKind = "message"
		def["agentless"] = true
		step["type"] = "notify"
		step["notify"] = map[string]string{"to": "role:OWNER", "title": story.Name, "body": story.Reason + " " + story.Context}
	case "question", "link", "credential_request":
		agent, err := resolveAgentID(p.c, inboxActionAgentSlug())
		if err != nil {
			return r, err
		}
		sum := sha256.Sum256([]byte(p.ws + "/" + slug + "/" + agent))
		chat := "c" + hex.EncodeToString(sum[:12])
		if err := opsRequest(p.c, "POST", "/api/v1/agents/"+url.PathEscape(agent)+"/chats", map[string]string{"session_id": chat, "origin": "CLI"}, nil); err != nil {
			return r, err
		}
		typ := "TEXT"
		args := map[string]any{"chat_id": chat, "reason": story.Reason, "context": story.Context, "from_slug": "alex"}
		if kind == "link" {
			typ = "LINK"
			args["metadata"] = strings.TrimRight(p.c.BaseURL, "/") + "/inbox/"
		}
		if kind == "credential_request" {
			typ = "CREDENTIAL"
			meta, err := json.Marshal(map[string]any{"name": story.Name, "type": "SECRET", "purpose": story.Reason, "hosts": []string{"portal.invalid"}})
			if err != nil {
				return r, err
			}
			args["metadata"] = string(meta)
		}
		args["type"] = typ
		step["type"] = "crewship"
		step["action"] = "escalation.create"
		step["args"] = args
	default:
		return r, errors.New("unknown inbox producer")
	}
	before, err := p.cards(inboxKind)
	if err != nil {
		return r, err
	}
	id, hash, err := p.ensureInboxRoutine(slug, body, kind == "routine_proposal", true)
	if err != nil {
		return r, err
	}
	source := "routineprop:" + p.ws + ":" + slug
	if kind != "routine_proposal" {
		run, err := p.actionRun(ctx, slug, id, hash)
		if err != nil {
			return r, err
		}
		source = run.ID + ":sample"
		if kind != "routine_update" {
			var esc struct {
				Decision, Status, Reason string
				ID                       string `json:"escalation_id" yaml:"escalation_id"`
			}
			if err := json.Unmarshal([]byte(run.Steps["sample"]), &esc); err != nil || esc.ID == "" {
				if kind == "credential_request" && esc.Decision == "deny" && esc.Status == "DENIED" && esc.Reason == "Keeper not configured" {
					r.ID = run.ID
					r.Status = "PREREQ"
					r.Detail = "Keeper not configured; decision=deny"
					return r, nil
				}
				return r, errors.New("producer returned no escalation receipt")
			}
			source = esc.ID
		}
	}
	item, err := p.findAction(inboxKind, func(x actionItem) bool {
		if x.Source != source {
			return false
		}
		switch kind {
		case "routine_proposal":
			return x.Payload["pipeline_id"] == id && x.Payload["kind"] == "routine_proposal"
		case "routine_update":
			return x.Payload["subkind"] == "routine_update" && x.Payload["step_id"] == "sample"
		case "question":
			return x.Payload["escalation_type"] == "TEXT"
		case "link":
			return x.Payload["escalation_type"] == "LINK"
		default:
			return x.Payload["escalation_type"] == "CREDENTIAL" && x.Payload["needs_credential_value"] == true
		}
	})
	if err != nil {
		return r, err
	}
	if item.ID == "" {
		return r, errors.New("domain receipt has no matching inbox card")
	}
	r.ID = item.ID
	r.Status = "CREATED"
	for _, prior := range before {
		if prior.ID == item.ID {
			r.Status = "EXISTING"
			break
		}
	}
	if copy == "open" && item.State == "resolved" {
		return r, errors.New("open sample was resolved by an operator")
	}
	if copy == "history" && item.State != "resolved" {
		switch kind {
		case "routine_proposal":
			err = opsRequest(p.c, "POST", p.root+"/pipelines/"+slug+"/approve", map[string]string{}, nil)
		case "routine_update":
			err = opsRequest(p.c, "PATCH", "/api/v1/inbox/"+url.PathEscape(item.ID), map[string]string{"state": "resolved"}, nil)
		default:
			decision := map[string]string{"action": "approve", "resolution": "Approved."}
			if kind == "credential_request" {
				decision = map[string]string{"action": "reject"}
			}
			err = opsRequest(p.c, "PATCH", "/api/v1/escalations/"+url.PathEscape(source)+"/resolve", decision, nil)
		}
		if err != nil {
			return r, err
		}
		r.Status = "CREATED"
	}
	var detail actionItem
	if err = opsRequest(p.c, "GET", "/api/v1/inbox/"+url.PathEscape(item.ID), nil, &detail); err != nil {
		return r, err
	}
	if detail.ID != item.ID || detail.Source != source || (detail.State == "resolved") != (copy == "history") {
		return r, errors.New("domain decision not visible in inbox")
	}
	return r, nil
}

func (p inboxProducer) moreActions(ctx context.Context, out io.Writer) ([]datasetStepResult, error) {
	var rows []datasetStepResult
	var errs []error
	for _, kind := range []string{"routine_proposal", "routine_update", "question", "link", "credential_request", "hire", "skill_proposal", "artifact_creation_held", "autonomy_hold", "issue_ready", "gate.tool_call", "credential_approval"} {
		gateHistoryFailed := false
		for _, copy := range []string{"history", "open"} {
			if gateHistoryFailed {
				r := datasetStepResult{Step: "inbox.gate.tool_call.open", Status: "MISSING", Detail: "historical gate run has not been verified as stopped"}
				rows = append(rows, r)
				fmt.Fprintln(out, r.Step, r.Status)
				continue
			}
			window, cancel := context.WithTimeout(ctx, 3*time.Minute)
			r, err := p.actionExample(window, kind, copy)
			cancel()
			if err != nil {
				if r.Status != "FAILED" {
					r.Status = "MISSING"
				}
				r.Detail = err.Error()
				gateHistoryFailed = kind == "gate.tool_call" && copy == "history"
				errs = append(errs, fmt.Errorf("%s: %w", r.Step, err))
			}
			rows = append(rows, r)
			fmt.Fprintln(out, r.Step, r.Status)
		}
	}
	return rows, errors.Join(errs...)
}

func (p inboxProducer) markTriggerRead(id string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.history.read", ID: id, Status: "EXISTING"}
	path := "/api/v1/inbox/" + url.PathEscape(id)
	var item actionItem
	if err := opsRequest(p.c, "GET", path, nil, &item); err != nil {
		return r, err
	}
	matches := func() bool {
		return item.ID == id && item.Workspace == p.ws && item.Payload["kind"] == "routine_trigger_activation" && item.Payload["slug"] == storyFor("escalation", "open").Slug() && item.Payload["schedule_id"] != "" && item.Source == fmt.Sprint("routinetrigger:", p.ws, ":", item.Payload["schedule_id"])
	}
	if !matches() {
		return r, errors.New("unexpected activation card")
	}
	if item.State == "read" {
		return r, nil
	}
	if item.State != "unread" {
		return r, errors.New("activation card already decided")
	}
	if err := opsRequest(p.c, "PATCH", path, map[string]string{"state": "read"}, nil); err != nil {
		return r, err
	}
	item = actionItem{}
	if err := opsRequest(p.c, "GET", path, nil, &item); err != nil {
		return r, err
	}
	if !matches() || item.State != "read" {
		return r, errors.New("read state not visible")
	}
	r.Status = "CREATED"
	return r, nil
}

func (p inboxProducer) hireExample(copy string, story inboxStory) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox.hire." + copy, Status: "FAILED"}
	reason := story.Reason
	match := func(item actionItem) bool {
		return item.Source != "" && item.Payload["agent_id"] == item.Source && item.Payload["crew_id"] == p.crew && item.Payload["kind"] == "hire" && strings.HasSuffix(item.Body, "\n\n**Reason:** "+reason)
	}
	item, err := p.findAction("waitpoint", match)
	if err != nil {
		return r, err
	}
	if item.ID == "" {
		var crew struct {
			ID, Slug  string
			Workspace string `json:"workspace_id" yaml:"workspace_id"`
		}
		if err := opsRequest(p.c, "GET", "/api/v1/crews/"+url.PathEscape(p.crew), nil, &crew); err != nil {
			return r, err
		}
		if crew.ID != p.crew || crew.Slug != seeddata.BoardCrew || crew.Workspace != p.ws {
			return r, errors.New("hire crew identity differs")
		}
		guided, err := p.guidedCrew()
		if err != nil {
			return r, err
		}
		if !guided {
			r.Status = "PREREQ"
			r.Detail = "hire approval requires a guided crew"
			return r, nil
		}
		const template = "api-integrations"
		var installed struct{ ID, Slug string }
		err = opsRequest(p.c, "GET", "/api/v1/crew-templates/"+template, nil, &installed)
		if errors.Is(err, opsHTTPError(404)) {
			r.Status = "PREREQ"
			r.Detail = "crew template " + template + " not installed"
			return r, nil
		}
		if err != nil {
			return r, err
		}
		if installed.ID == "" || installed.Slug != template {
			return r, errors.New("hire template identity differs")
		}
		lead, err := resolveAgentID(p.c, inboxActionAgentSlug())
		if err != nil {
			return r, err
		}
		path := filepath.Join(p.dir, "hire-"+copy)
		if err := reserveDatasetFile(path, nil); errors.Is(err, os.ErrExist) {
			return r, hireReservationError(path)
		} else if err != nil {
			return r, err
		}
		var receipt struct {
			ID      string
			Card    string `json:"inbox_item_id" yaml:"inbox_item_id"`
			Pending bool   `json:"pending_review" yaml:"pending_review"`
		}
		if err = opsRequest(p.c, "POST", "/api/v1/agents/hire", map[string]any{"crew_id": p.crew, "template_slug": template, "ttl_minutes": 1440, "parent_lead_id": lead, "reason": reason}, &receipt); err != nil {
			var status opsHTTPError
			if errors.As(err, &status) && confirmedHireRejection(status) {
				if writeErr := memory.WriteFileDurable(path, []byte(fmt.Sprintf("rejected %d\n", int(status))), 0600); writeErr != nil {
					return r, writeErr
				}
				return r, fmt.Errorf("hire submission rejected: %w; reservation retained", err)
			}
			return r, err
		}
		if !receipt.Pending || receipt.ID == "" || receipt.Card == "" {
			return r, errors.New("hire did not produce an approval waitpoint")
		}
		item, err = p.findAction("waitpoint", match)
		if err != nil {
			return r, err
		}
		if item.ID != receipt.Card || item.Source != receipt.ID {
			return r, errors.New("hire receipt does not match inbox")
		}
		r.Status = "CREATED"
	} else {
		r.Status = "EXISTING"
	}
	r.ID = item.ID
	var agent struct {
		ID, Status string
		Crew       string `json:"crew_id" yaml:"crew_id"`
		Reason     string `json:"hire_reason" yaml:"hire_reason"`
		Ephemeral  bool
	}
	if err := opsRequest(p.c, "GET", "/api/v1/agents/"+url.PathEscape(item.Source), nil, &agent); err != nil {
		r.Status = "FAILED"
		return r, err
	}
	if agent.ID != item.Source || agent.Crew != p.crew || !matchesInitialHireReason(agent.Reason, reason) || !agent.Ephemeral ||
		(item.State != "resolved" && (agent.Status != "PENDING_REVIEW" || (item.State != "read" && item.State != "unread"))) ||
		(item.State == "resolved" && agent.Status == "PENDING_REVIEW") {
		return r, errors.New("hire approval does not match the source agent")
	}
	if copy == "history" && item.State != "resolved" {
		if err := opsRequest(p.c, "POST", "/api/v1/agents/"+url.PathEscape(item.Source)+"/approve-hire", map[string]string{}, nil); err != nil {
			return r, err
		}
		r.Status = "CREATED"
	}
	var detail actionItem
	if err := opsRequest(p.c, "GET", "/api/v1/inbox/"+url.PathEscape(item.ID), nil, &detail); err != nil {
		r.Status = "FAILED"
		return r, err
	}
	if detail.ID != item.ID || detail.Workspace != p.ws || !match(detail) || (detail.State == "resolved") != (copy == "history") {
		return r, errors.New("hire approval state differs from catalog")
	}
	return r, nil
}

// The hire API records its initial reason as one UTC audit line. A later
// rehire appends a line and belongs to a different lifecycle decision.
func matchesInitialHireReason(audit, reason string) bool {
	entry, ok := strings.CutPrefix(audit, "[")
	if !ok {
		return false
	}
	stamp, text, ok := strings.Cut(entry, "] hire: ")
	if !ok || text != reason {
		return false
	}
	t, err := time.Parse(time.RFC3339, stamp)
	return err == nil && t.UTC().Format(time.RFC3339) == stamp
}

// These responses reject the hire before insertion. Transport and server
// failures may follow a committed hire, so their reservations stay ambiguous.
func confirmedHireRejection(status opsHTTPError) bool {
	switch status {
	case 400, 403, 404, 429:
		return true
	}
	return false
}

func hireReservationError(path string) error {
	f, err := openNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !authFilePermOK(f, info) {
		return errors.New("invalid private hire reservation")
	}
	data, err := io.ReadAll(io.LimitReader(f, 32))
	if err != nil {
		return err
	}
	var status int
	if _, err := fmt.Sscanf(string(data), "rejected %d", &status); err == nil &&
		string(data) == fmt.Sprintf("rejected %d\n", status) && confirmedHireRejection(opsHTTPError(status)) {
		return fmt.Errorf("previous hire rejected: server returned HTTP %d; reservation retained", status)
	}
	return errors.New("previous hire outcome unknown; inspect the reserved submission")
}

func (p inboxProducer) guidedCrew() (bool, error) {
	var policy struct {
		Crew  string `json:"crew_id" yaml:"crew_id"`
		Level string `json:"autonomy_level" yaml:"autonomy_level"`
	}
	if err := opsRequest(p.c, "GET", "/api/v1/crews/"+url.PathEscape(p.crew)+"/policy", nil, &policy); err != nil {
		return false, err
	}
	if policy.Crew != p.crew || policy.Level == "" {
		return false, errors.New("policy does not identify the producer crew")
	}
	return policy.Level == "guided", nil
}

// inboxActionAgentSlug names the demo agent that raises question, link and
// credential-request cards. It is a function, not a literal, so the CLI route
// contract reads the agent segment as a runtime value instead of a path.
func inboxActionAgentSlug() string { return "alex" }
