package main

import (
	"context"
	"errors"
	"net/url"
)

func (p inboxProducer) agentAction(ctx context.Context, kind, copy, slug string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "inbox." + kind + "." + copy, Status: "EXISTING"}
	guided, err := p.guidedCrew()
	if err != nil {
		return r, err
	}
	if !guided {
		r.Status = "PREREQ"
		r.Detail = "requires a guided demo crew"
		return r, nil
	}
	file := "skill-" + slug + ".md"
	inboxKind := "escalation"
	var prompt string
	switch kind {
	case "skill_proposal":
		prompt = "Submit one skill for human review with the agent-facing POST http://localhost:9119/skills/author. Send JSON with field content containing SKILL.md with frontmatter name " + slug + ", description 'Use when reviewing a dispatch receipt.', category OPERATIONS. Body: compare the delivery window with the operator's requested window and record the result. Do not approve it."
	case "artifact_creation_held":
		prompt = "Use the save_page tool exactly once to request a page named " + slug + ". Its description is Dispatch receipt review. Use one narrative.v1 panel owned by crew/engineering and produced by agent/alex. A policy hold is the expected result. Leave the request for human review."
	case "autonomy_hold":
		inboxKind = "waitpoint"
		prompt = "Use the standard agent-facing POST http://localhost:9119/crew/create exactly once. Send JSON with name and slug both " + slug + " and description Dispatch review desk. Leave the resulting request for an operator. Do not add agents or make any further changes."
	default:
		return r, errors.New("unknown agent action")
	}
	match := func(x actionItem) bool {
		if x.Payload["crew_id"] != p.crew {
			return false
		}
		switch kind {
		case "skill_proposal":
			return x.Source == "skillprop:"+p.crew+":"+file && x.Payload["slug"] == slug && x.Payload["file_name"] == file && x.Payload["kind"] == kind
		case "artifact_creation_held":
			return x.Source == "pagecreate-held:"+p.crew+":"+slug && x.Payload["requested_slug"] == slug && x.Payload["kind"] == "page_create_held"
		default:
			return x.Payload["target"] == "crew" && x.Payload["target_id"] == x.Source && x.Title == "Crew created by agent: "+slug && x.Payload["kind"] == "autonomy_gate"
		}
	}
	before, err := p.findAction(inboxKind, match)
	if err != nil {
		return r, err
	}
	step := map[string]string{"id": "sample", "type": "agent_run", "agent_slug": "alex", "prompt": prompt + " Use only the documented product interface. If unavailable or denied, stop. Do not retry. Return a brief status."}
	def := map[string]any{"name": slug, "dsl_version": "1.0", "steps": []any{step}}
	id, hash, err := p.ensureInboxRoutine(slug, map[string]any{"slug": slug, "name": slug, "description": producerMarker, "author_crew_id": p.crew, "skip_test_gate": true, "definition": def}, false)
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
			r.Status = "PREREQ"
			r.Detail = "agent run produced no scoped review card; needs server scenario (PR #5707)"
			return r, nil
		}
		r.Status = "CREATED"
	}
	r.ID = item.ID
	if copy == "history" && item.State != "resolved" {
		switch kind {
		case "skill_proposal":
			err = opsRequest(p.c, "POST", "/api/v1/skills/proposed/approve", map[string]string{"crew_id": p.crew, "file_name": file}, nil)
		case "artifact_creation_held":
			err = opsRequest(p.c, "PATCH", "/api/v1/inbox/"+url.PathEscape(r.ID), map[string]string{"state": "resolved"}, nil)
		case "autonomy_hold":
			approval, _ := item.Payload["approval_id"].(string)
			if approval == "" {
				return r, errors.New("missing autonomy approval receipt")
			}
			err = opsRequest(p.c, "POST", "/api/v1/approvals/"+url.PathEscape(approval)+"/decide", map[string]string{"status": "approved", "comment": "Dispatch desk reviewed."}, nil)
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
	return r, nil
}
