package main

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

func (p inboxProducer) agentAction(ctx context.Context, kind, copy string, story inboxStory) (datasetStepResult, error) {
	slug := story.Slug()
	r := datasetStepResult{Step: "inbox." + kind + "." + copy, Status: "EXISTING"}
	guided, err := p.guidedCrew()
	if err != nil {
		return r, err
	}
	if !guided {
		r.Status = "PREREQ"
		r.Detail = "requires a guided crew"
		return r, nil
	}
	file := "skill-" + slug + ".md"
	inboxKind := "escalation"
	var prompt string
	switch kind {
	case "credential_approval":
		prompt = "Propose one new credential for human review through the documented agent-facing /escalate tool. Use type CREDENTIAL, reason exactly \"" + story.Reason + "\", metadata name exactly \"" + story.Name + "\", type SECRET, provider NONE. Generate 32 random bytes using the operating system cryptographic RNG inside the process making the proposal. Encode them there for metadata.value. The random value is unused and has no authority. Keep it entirely in that process and the single private request body: never print, log, persist, place in command arguments, or return the value or request headers. Do not read existing credentials, use an external service, approve a proposal, or supply a credential to an ask. Bound the client wait to twenty seconds. A timeout is not permission to repeat the request."
	case "skill_proposal":
		prompt = "Submit one skill for human review with the agent-facing POST http://localhost:9119/skills/author, authenticated as SIDECAR AUTH shows. Send JSON with field content containing SKILL.md with frontmatter name " + slug + ", description \"" + story.Reason + "\" (in double quotes), category OPERATIONS. Body: two short steps in plain English that carry out that description for the shop. Do not approve it."
	case "artifact_creation_held":
		prompt = "Use the save_page tool exactly once to request a page with the slug " + slug + " and the title \"" + story.Name + "\". Its description is \"" + story.Reason + "\". Use one narrative.v1 panel owned by crew/engineering and produced by agent/alex. A policy hold is the expected result. Leave the request for human review."
	case "autonomy_hold":
		inboxKind = "waitpoint"
		prompt = "Use the standard agent-facing POST http://localhost:9119/crew/create exactly once, authenticated as SIDECAR AUTH shows. Send JSON with name \"" + story.Name + "\", slug " + slug + " and description \"" + story.Reason + "\". Leave the resulting request for an operator. Do not add agents or make any further changes."
	default:
		return r, errors.New("unknown agent action")
	}
	match := func(x actionItem) bool {
		if x.Payload["crew_id"] != p.crew {
			return false
		}
		switch kind {
		case "credential_approval":
			cid, _ := x.Payload["credential_id"].(string)
			return cid != "" && x.Payload["credential_name"] == story.Name && x.Payload["reason"] == story.Reason && x.Payload["escalation_type"] == "CREDENTIAL" && x.Payload["has_pending_credential"] == true
		case "skill_proposal":
			return x.Source == "skillprop:"+p.crew+":"+file && x.Payload["slug"] == slug && x.Payload["file_name"] == file && x.Payload["kind"] == kind
		case "artifact_creation_held":
			return x.Source == "pagecreate-held:"+p.crew+":"+slug && x.Payload["requested_slug"] == slug && x.Payload["kind"] == "page_create_held"
		default:
			return x.Payload["target"] == "crew" && x.Payload["target_id"] == x.Source && x.Title == "Crew created by agent: "+story.Name && x.Payload["kind"] == "autonomy_gate"
		}
	}
	before, err := p.findAction(inboxKind, match)
	if err != nil {
		return r, err
	}
	step := map[string]string{"id": "sample", "type": "agent_run", "agent_slug": "alex", "prompt": prompt + " Use only the documented product interface. If unavailable or denied, stop. Do not retry. Return a brief status."}
	def := map[string]any{"name": slug, "dsl_version": "1.0", "steps": []any{step}}
	id, hash, err := p.ensureInboxRoutine(slug, map[string]any{"slug": slug, "name": story.Name, "description": producerMarker, "author_crew_id": p.crew, "skip_test_gate": true, "definition": def}, false, true)
	if err != nil {
		return r, err
	}
	item := before
	if item.ID == "" {
		_, err = p.actionRun(ctx, slug, id, hash)
		if err != nil {
			return r, err
		}
		item, err = p.findAction(inboxKind, match)
		if err != nil {
			return r, err
		}
		if item.ID == "" {
			return r, errors.New("completed agent run has no matching inbox card")
		}
		r.Status = "CREATED"
	}
	r.ID = item.ID
	if kind == "credential_approval" {
		if err := p.checkCredentialProposal(item, story); err != nil {
			return r, err
		}
	}
	if copy == "history" && item.State != "resolved" {
		switch kind {
		case "credential_approval":
			err = opsRequest(p.c, "PATCH", "/api/v1/escalations/"+url.PathEscape(item.Source)+"/resolve", map[string]string{"action": "reject"}, nil)
		case "skill_proposal":
			err = opsRequest(p.c, "POST", "/api/v1/skills/proposed/approve", map[string]string{"crew_id": p.crew, "file_name": file}, nil)
		case "artifact_creation_held":
			err = opsRequest(p.c, "PATCH", "/api/v1/inbox/"+url.PathEscape(r.ID), map[string]string{"state": "resolved"}, nil)
		case "autonomy_hold":
			approval, _ := item.Payload["approval_id"].(string)
			if approval == "" {
				return r, errors.New("missing autonomy approval receipt")
			}
			err = opsRequest(p.c, "POST", "/api/v1/approvals/"+url.PathEscape(approval)+"/decide", map[string]string{"status": "approved", "comment": "Approved."}, nil)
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
	if detail.ID != r.ID || !match(detail) || detail.Workspace != p.ws || (detail.State == "resolved") != (copy == "history") {
		return r, errors.New("agent action disposition differs from catalog")
	}
	if kind == "credential_approval" {
		if err := p.checkCredentialProposal(detail, story); err != nil {
			return r, err
		}
	}
	return r, nil
}

func (p inboxProducer) checkCredentialProposal(item actionItem, story inboxStory) error {
	id, _ := item.Payload["credential_id"].(string)
	if id == "" {
		return errors.New("proposal has no linked credential")
	}
	var meta map[string]any
	err := opsRequest(p.c, "GET", "/api/v1/credentials/"+url.PathEscape(id), nil, &meta)
	if err == nil {
		for _, field := range []string{"value", "encrypted_value", "secret", "password"} {
			if _, ok := meta[field]; ok {
				return errors.New("credential detail includes an unexpected value field")
			}
		}
		if meta["id"] != id || meta["name"] != story.Name || meta["type"] != "SECRET" || meta["provider"] != "NONE" {
			return errors.New("unexpected vault metadata")
		}
		if item.State == "resolved" && meta["status"] != "REJECTED" {
			return errors.New("resolved proposal still has a live credential")
		}
		if item.State != "resolved" && meta["status"] == "PENDING_APPROVAL" {
			return nil
		}
	} else if err != opsHTTPError(404) || item.State != "resolved" {
		return err
	}
	if item.State != "resolved" {
		return errors.New("proposal is no longer pending")
	}
	for offset := 0; ; offset += 100 {
		var rows []struct {
			ID, Reason, Action, Type string
			Credential               string `json:"credential_id" yaml:"credential_id"`
		}
		if err := opsRequest(p.c, "GET", "/api/v1/crews/"+url.PathEscape(p.crew)+"/escalations?limit=100&offset="+strconv.Itoa(offset), nil, &rows); err != nil {
			return err
		}
		for _, e := range rows {
			if e.ID == item.Source && e.Reason == story.Reason && e.Credential == id && e.Type == "CREDENTIAL" && e.Action == "reject" {
				return nil
			}
		}
		if len(rows) < 100 {
			return errors.New("missing rejected credential proposal receipt")
		}
	}
}
