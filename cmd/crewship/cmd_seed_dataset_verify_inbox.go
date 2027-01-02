package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

type verifyInboxKind struct{ key, kind, field, value, sourceField string }

var verifyInboxCatalog = []verifyInboxKind{
	{"approval_step", "waitpoint", "", "", "pipeline_run_id"}, {"run_needs_input", "run_needs_human", "", "", ""},
	{"question", "escalation", "escalation_type", "TEXT", ""}, {"link", "escalation", "escalation_type", "LINK", ""},
	{"keeper_access_request", "escalation", "request_type", "access", "request_id"}, {"credential_request", "escalation", "escalation_type", "CREDENTIAL", ""}, {"credential_approval", "escalation", "escalation_type", "CREDENTIAL", "credential_id"},
	{"hire", "waitpoint", "kind", "hire", ""}, {"autonomy_hold", "", "kind", "autonomy_gate", "approval_id"},
	{"skill_proposal", "escalation", "kind", "skill_proposal", ""}, {"routine_proposal", "escalation", "kind", "routine_proposal", ""},
	{"memory_proposal", "memory_consolidation", "", "", "proposal_id"}, {"artifact_creation_held", "escalation", "kind", "page_create_held", "requested_slug"},
	{"routine_trigger_ready", "", "kind", "routine_trigger_activation", "schedule_id"}, {"reply", "message", "", "", "chat_url"}, {"issue_ready", "message", "", "", "issue_identifier"},
	{"missed_schedule", "schedule_missed", "", "", "schedule_id"}, {"paused_schedule", "schedule_circuit_breaker_tripped", "", "", "schedule_id"},
	{"routine_update", "message", "subkind", "routine_update", ""}, {"mention", "message", "subkind", "mention", "conversation_id"},
	{"digest", "message", "subkind", "digest", ""}, {"agent_request_result", "message", "subkind", "agent_request_result", "page_id"},
	{"failed_run", "failed_run", "", "", ""}, {"webhook", "webhook_fire_failed", "", "", ""}, {"automation_enqueue_failed", "automation_enqueue_failed", "", "", "automation_id"},
	{"backup_incident", "message", "subkind", "backup_incident", "incident_id"}, {"provider_login", "message", "action", "relogin", "credential_id"},
	{"system_notice", "message", "subkind", "audit_verification", "verification_id"},
}

func (k verifyInboxKind) matches(r verifyObject) bool {
	p := vfObject(r, "payload")
	if vfString(r, "id") == "" || vfString(r, "source_id") == "" || vfBool(r, "source_missing") || k.kind != "" && k.kind != vfString(r, "kind") || k.field != "" && vfString(p, k.field) != k.value || k.sourceField != "" && vfString(p, k.sourceField) == "" {
		return false
	}
	switch k.key {
	case "credential_request":
		return vfBool(p, "needs_credential_value")
	case "credential_approval":
		return vfBool(p, "has_pending_credential")
	case "reply":
		return vfString(p, "subkind") == "" && vfString(p, "conversation_id") == "" && vfString(r, "target_user_id") != ""
	case "mention":
		return vfString(r, "target_role") == "" && vfString(r, "source_id") == "mention_"+vfString(p, "conversation_id")+"_"+vfString(r, "target_user_id")
	case "agent_request_result":
		return vfString(r, "source_id") == "document-result:"+vfString(p, "page_id") && vfString(r, "target_user_id") != ""
	case "run_needs_input":
		return vfObject(p, "context") != nil
	}
	return true
}

func (v *datasetVerifier) inboxPages(approvals bool) ([]verifyObject, error) {
	var out []verifyObject
	cursor := ""
	seen := map[string]bool{}
	for {
		path := "/api/v1/inbox?state=all&limit=200&cursor=" + url.QueryEscape(cursor)
		if approvals {
			path = fmt.Sprintf("/api/v1/approvals?status=all&limit=200&offset=%d", len(out))
		}
		obj, e := v.object(path)
		if e != nil {
			return nil, e
		}
		rows, ok := vfArray(obj["rows"])
		if _, exists := obj["rows"]; !exists || (!ok && obj["rows"] != nil) {
			return nil, errors.New("invalid inbox list")
		}
		out = append(out, rows...)
		if !vfBool(obj, "has_more") {
			return out, nil
		}
		cursor = vfString(obj, "next_cursor")
		if len(rows) == 0 || !approvals && (cursor == "" || seen[cursor]) {
			return nil, errors.New("invalid inbox continuation")
		}
		seen[cursor] = true
	}
}

func (v *datasetVerifier) inbox() {
	v.mentionRoom, v.mentionID = v.findMentionSource()
	items, e := v.inboxPages(false)
	docs, docsErr := v.object("/api/v1/documents/status")
	var read, resolved []string
	for _, k := range verifyInboxCatalog {
		key := "inbox." + k.key
		if k.key == "agent_request_result" && (docsErr != nil || docs["enabled"] == nil) {
			v.row(key, "FAILED")
			continue
		}
		if k.key == "agent_request_result" && docsErr == nil && docs["enabled"] == false {
			v.row(key, "PREREQ")
			continue
		}
		var ids, history []string
		observed := false
		verifiedSource := false
		rowErr := e
		personal := k.key == "mention" || k.key == "agent_request_result" || k.key == "reply"
		if personal && (v.owner == "" || v.owner != v.actor) {
			v.row(key, "POLICY")
			continue
		}
		for _, r := range items {
			if vfString(r, "workspace_id") != v.ws {
				continue
			}
			if k.key == "mention" {
				targetSource := "mention_" + v.mentionRoom + "_" + v.owner
				if v.mentionRoom == "" || vfString(r, "target_user_id") != v.owner || (vfString(vfObject(r, "payload"), "conversation_id") != v.mentionRoom && vfString(r, "source_id") != targetSource) {
					continue
				}
			}
			// A projection with a stale or malformed source still exists.
			if (k.kind == "" || vfString(r, "kind") == k.kind) && (k.field == "" || vfString(vfObject(r, "payload"), k.field) == k.value) {
				payload := vfObject(r, "payload")
				switch k.key {
				case "credential_request":
					observed = observed || !vfBool(payload, "has_pending_credential") || vfBool(payload, "needs_credential_value")
				case "issue_ready":
					observed = observed || vfString(payload, "issue_identifier") != "" || strings.HasPrefix(vfString(r, "source_id"), "issue_review_") || vfString(payload, "new_status") == "REVIEW"
				default:
					observed = true
				}
			}
			if !k.matches(r) {
				continue
			}
			if personal && vfString(r, "target_user_id") != v.owner {
				continue
			}
			valid, err := v.inboxSource(k, r)
			if err != nil {
				if !errors.Is(err, datasetHTTPStatus(404)) {
					rowErr = err
				}
				continue
			}
			if !valid {
				continue
			}
			verifiedSource = true
			id := vfString(r, "id")
			switch vfString(r, "state") {
			case "read":
				read = append(read, id)
				if vfBool(r, "blocking") {
					ids = append(ids, id)
				}
			case "resolved":
				resolved = append(resolved, id)
				history = append(history, id)
			case "unread":
				ids = append(ids, id)
			}
		}
		if k.key == "mention" && observed && !verifiedSource && rowErr == nil {
			rowErr = errors.New("matching mention card has no verifiable source")
		}
		if k.key == "hire" || k.key == "issue_ready" {
			v.producerCardEvidence(key, rowErr, observed, ids)
			// The seed produces a resolved history copy next to the open one
			// and reports each; verify holds both to the same criterion.
			main := v.rows[len(v.rows)-1]
			switch {
			case len(history) > 0:
				v.evidence(key+".history", nil, history...)
			case main.status == "OK":
				v.row(key+".history", "MISSING")
				v.rows[len(v.rows)-1].detail = "no resolved history card"
			default:
				v.row(key+".history", main.status)
				v.rows[len(v.rows)-1].detail = main.detail
			}
			continue
		}
		if len(ids) > 0 {
			rowErr = nil
		}
		v.scenarioEvidence(key, rowErr, observed, ids...)
		row := &v.rows[len(v.rows)-1]
		if (k.key == "credential_request" || k.key == "keeper_access_request") && rowErr == nil && !observed && row.status == "MISSING" {
			if receipts := v.keeperDenials(); len(receipts) == 2 {
				row.status, row.ids, row.detail = "PREREQ", receipts, "Keeper not configured; both credential requests denied"
			}
		}
		if len(history) > 0 || k.key == "run_needs_input" || k.key == "routine_trigger_ready" || k.key == "missed_schedule" || k.key == "paused_schedule" || k.key == "webhook" {
			v.scenarioEvidence(key+".history", rowErr, observed, history...)
		}
	}
	v.instanceScenarioPrerequisite()
	// Read state is per person. The seed marks the sample card read in the
	// demo owner's session, so another reader cannot observe that marker.
	if v.owner == "" || v.owner != v.actor {
		v.row("inbox.history.read", "POLICY")
		v.rows[len(v.rows)-1].detail = "read state is per person; verify as the demo owner"
	} else {
		v.evidence("inbox.history.read", e, read...)
	}
	v.evidence("inbox.history.resolved", e, resolved...)
	approvals, err := v.inboxPages(true)
	v.verifyToolGates(err)
	for _, kind := range []string{"destructive_op", "cost_threshold", "target_environment", "custom"} {
		var active, history []string
		gateErr := err
		observed := false
		for _, r := range approvals {
			id := vfString(r, "id")
			if vfString(r, "kind") != kind {
				continue
			}
			correlation := vfObject(vfObject(r, "payload"), "correlation")
			if _, marked := correlation["demo_sample"]; !marked {
				continue
			}
			observed = true
			if vfString(correlation, "demo_sample") != id {
				continue
			}
			if id == "" {
				continue
			}
			detail, readErr := v.object("/api/v1/approvals/" + url.PathEscape(id))
			if readErr != nil {
				if !errors.Is(readErr, datasetHTTPStatus(404)) {
					gateErr = readErr
				}
				continue
			}
			if vfString(detail, "id") != id || vfString(detail, "kind") != kind || vfString(detail, "status") != vfString(r, "status") {
				continue
			}
			switch vfString(r, "status") {
			case "pending":
				active = append(active, id)
			case "approved", "denied":
				history = append(history, id)
			}
		}
		v.scenarioEvidence("inbox.gate."+kind, gateErr, observed, active...)
		if kind == "custom" {
			v.scenarioEvidence("inbox.history.custom", gateErr, observed, history...)
		}
	}
	for _, k := range []string{"dm", "email", "security_notice", "ownership_transfer"} {
		v.row("inbox."+k, "SKIP")
	}
}

// A producer prerequisite can explain an absent card only after a successful
// inbox read. An observed card with a stale source still needs repair.
func (v *datasetVerifier) producerCardEvidence(area string, readErr error, observed bool, ids []string) {
	if readErr != nil {
		v.row(area, "FAILED")
		return
	}
	if observed || len(ids) > 0 {
		v.evidence(area, nil, ids...)
		return
	}
	status, detail := "MISSING", ""
	switch area {
	case "inbox.hire":
		template, err := v.object("/api/v1/crew-templates/api-integrations")
		switch {
		case errors.Is(err, datasetHTTPStatus(404)):
			status, detail = "PREREQ", "crew template api-integrations not installed"
		case err != nil || vfString(template, "slug") != "api-integrations" || vfString(template, "id") == "":
			status, detail = "FAILED", "could not verify crew template api-integrations"
		}
	case "inbox.issue_ready":
		if v.server == "" || os.Getenv("SEED_DEV_ISSUE_REVIEW_SERVER") != v.server {
			status, detail = "SKIP", "SEED_DEV_ISSUE_REVIEW_SERVER does not match the selected server"
		}
	}
	v.row(area, status)
	v.rows[len(v.rows)-1].detail = detail
}

// The scenario endpoint accepts POST only. A GET cannot execute a scenario.
// An absent endpoint returns 404; a registered POST endpoint returns 405.
func (v *datasetVerifier) checkScenarioPrerequisite() {
	_, err := v.read("/api/v1/demo/scenarios")
	switch {
	case errors.Is(err, datasetHTTPStatus(405)):
		return
	case errors.Is(err, datasetHTTPStatus(404)):
		// Existing producer evidence wins even on a server without this route.
		for i, r := range v.rows {
			if r.scenarioAbsent && r.area == "inbox.mention" {
				if id := v.mentionID; id != "" {
					v.rows[i].status, v.rows[i].ids, v.rows[i].detail = "PREREQ", []string{id}, "human mention exists; projection unavailable on this release (operator attested)"
				}
				continue
			}
			if r.scenarioAbsent {
				v.rows[i].status = "PREREQ"
				v.rows[i].detail = "demo scenario route unavailable (HTTP 404, operator attested)"
			}
		}
	default:
		v.row("inbox.scenario-route", "FAILED")
	}
}

func requiresScenarioRoute(area string) bool {
	switch strings.TrimSuffix(area, ".history") {
	case "inbox.mention", "inbox.keeper_access_request", "inbox.memory_proposal", "inbox.issue_task_review",
		"inbox.digest", "inbox.automation_enqueue_failed",
		"inbox.backup_incident", "inbox.provider_login", "inbox.system_notice",
		"inbox.gate.destructive_op", "inbox.gate.cost_threshold", "inbox.gate.target_environment", "inbox.gate.custom", "inbox.history.custom":
		return true
	}
	return false
}

// Only an authoritative empty list can establish the missing prerequisite.
// If any matching projection exists, its source still needs to verify.
func (v *datasetVerifier) scenarioEvidence(area string, err error, observed bool, ids ...string) {
	v.evidence(area, err, ids...)
	row := &v.rows[len(v.rows)-1]
	row.scenarioAbsent = err == nil && !observed && requiresScenarioRoute(area) && row.status == "MISSING"
}

// instanceScenarioPrerequisite reports the instance-level demo scenarios as a
// prerequisite when they are authoritatively absent and the server confirms
// that the demo owner does not administer the instance, the only account
// those scenarios deliver to.
func (v *datasetVerifier) instanceScenarioPrerequisite() {
	var absent []int
	for i, row := range v.rows {
		switch row.area {
		case "inbox.backup_incident", "inbox.provider_login", "inbox.system_notice":
			if row.status == "MISSING" && row.scenarioAbsent {
				absent = append(absent, i)
			}
		}
	}
	if len(absent) == 0 {
		return
	}
	// The instance scenarios notify the demo owner personally, so another
	// reader cannot see the cards even when they exist.
	if v.owner != "" && v.actor != "" && v.owner != v.actor {
		for _, i := range absent {
			v.rows[i].status, v.rows[i].detail, v.rows[i].scenarioAbsent = "POLICY", "delivered to the demo owner; verify as the demo owner", false
		}
		return
	}
	resp, err := v.reader.Get("/api/v1/admin/instance/audit?limit=1")
	if err != nil {
		return
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusForbidden:
	case http.StatusOK:
		// The reader administers the instance, which says nothing about the
		// demo owner the scenarios deliver to. Ask the instance people list.
		if !v.demoOwnerLacksInstanceAdministration() {
			return
		}
	default:
		return
	}
	for _, i := range absent {
		v.rows[i].status, v.rows[i].detail, v.rows[i].scenarioAbsent = "PREREQ", datasetInstanceScenarioPrerequisite, false
	}
}

// demoOwnerLacksInstanceAdministration reports whether the instance people
// list authoritatively shows an active demo@crewship.ai account without
// instance administration. Any doubt leaves the rows MISSING.
func (v *datasetVerifier) demoOwnerLacksInstanceAdministration() bool {
	resp, err := v.reader.Get("/api/v1/admin/users")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var users []struct {
		Email         string  `json:"email" yaml:"email"`
		InstanceAdmin bool    `json:"instance_admin" yaml:"instance_admin"`
		SuspendedAt   *string `json:"suspended_at" yaml:"suspended_at"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&users) != nil {
		return false
	}
	for _, u := range users {
		if strings.EqualFold(u.Email, "demo@crewship.ai") && u.SuspendedAt == nil {
			return !u.InstanceAdmin
		}
	}
	return false
}
