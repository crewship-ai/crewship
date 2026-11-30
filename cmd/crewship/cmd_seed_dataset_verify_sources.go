package main

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Read the card through the same detail route as the inbox. Only this view
// reports a stale waitpoint or escalation. Some projections instead link to
// a domain resource and do not own a row in the escalation table.
func (v *datasetVerifier) inboxSource(k verifyInboxKind, listed verifyObject) (bool, error) {
	id := vfString(listed, "id")
	detail, e := v.object("/api/v1/inbox/" + url.PathEscape(id))
	if e != nil {
		return false, e
	}
	if vfString(detail, "id") != id || vfString(detail, "workspace_id") != v.ws || vfString(detail, "source_id") != vfString(listed, "source_id") || vfString(detail, "kind") != vfString(listed, "kind") || vfString(detail, "state") != vfString(listed, "state") {
		return false, nil
	}
	src := vfString(detail, "source_id")
	p := vfObject(detail, "payload")
	root := "/api/v1/workspaces/" + url.PathEscape(v.ws)
	objectMatches := func(path, field, want string) (bool, error) {
		if want == "" {
			return false, nil
		}
		o, e := v.object(path)
		return vfString(o, field) == want, e
	}
	listContains := func(path, key, want string) (bool, error) {
		if want == "" {
			return false, nil
		}
		rows, e := v.list(path, key)
		return vfFind(rows, "id", want) != nil, e
	}
	switch k.key {
	case "mention":
		return v.mentionSource(vfString(p, "conversation_id"))
	case "agent_request_result":
		return v.documentSource(vfString(p, "page_id"))
	case "question", "link", "credential_request", "credential_approval":
		return detail["source_missing"] == false, nil
	case "approval_step", "routine_update", "failed_run":
		run := vfString(p, "pipeline_run_id")
		if run == "" {
			run = vfString(p, "run_id")
		}
		if run == "" {
			return false, nil
		}
		row, e := v.object(root + "/pipeline-runs/" + url.PathEscape(run))
		if k.key == "approval_step" && detail["source_missing"] != false {
			return false, nil
		}
		if k.key == "failed_run" && !strings.EqualFold(vfString(row, "status"), "failed") {
			return false, e
		}
		return vfString(row, "id") == run, e
	case "run_needs_input":
		context := vfObject(p, "context")
		if src == "" || src != vfString(context, "run") {
			return false, nil
		}
		if slug := vfString(context, "routine"); slug != "" {
			run, e := v.object(root + "/pipeline-runs/" + url.PathEscape(src))
			return vfString(run, "id") == src && vfString(run, "pipeline_slug") == slug && vfString(run, "outcome") == "NEEDS_HUMAN", e
		}
		return vfString(context, "mission_id") != "" && vfString(context, "issue") != "", nil
	case "autonomy_hold":
		aid := vfString(p, "approval_id")
		return objectMatches("/api/v1/approvals/"+url.PathEscape(aid), "id", aid)
	case "reply":
		chat, agent := vfString(p, "chat_id"), vfString(p, "agent_id")
		if chat == "" || agent == "" || src != "chat_reply_"+chat+"_"+v.owner {
			return false, nil
		}
		return listContains("/api/v1/agents/"+url.PathEscape(agent)+"/chats?chat_id="+url.QueryEscape(chat), "chats", chat)
	case "issue_ready":
		return src == "issue_review_"+vfString(p, "mission_id") && vfString(p, "new_status") == "REVIEW", nil
	case "routine_trigger_ready":
		schedule, pipeline, slug := vfString(p, "schedule_id"), vfString(p, "pipeline_id"), vfString(p, "slug")
		if schedule == "" || pipeline == "" || slug == "" || src != "routinetrigger:"+v.ws+":"+schedule {
			return false, nil
		}
		rows, err := v.list(root+"/pipeline-schedules", "schedules")
		row := vfFind(rows, "id", schedule)
		return vfString(row, "target_pipeline_id") == pipeline && vfString(row, "target_pipeline_slug") == slug, err
	case "routine_proposal":
		slug := vfString(p, "slug")
		return objectMatches(root+"/pipelines/"+url.PathEscape(slug), "slug", slug)
	case "provider_login":
		cred := vfString(p, "credential_id")
		return objectMatches("/api/v1/credentials/"+url.PathEscape(cred), "id", cred)
	case "memory_proposal":
		proposal := vfString(p, "proposal_id")
		return objectMatches("/api/v1/consolidate/proposed/"+url.PathEscape(proposal)+"/explain", "proposal_id", proposal)
	case "missed_schedule", "paused_schedule":
		schedule := vfString(p, "schedule_id")
		if k.key == "missed_schedule" {
			stamp, ok := strings.CutPrefix(src, schedule+":")
			_, err := time.Parse(time.RFC3339, stamp)
			count, _ := p["missed_count"].(float64)
			policy := vfString(p, "catchup_policy")
			if !ok || err != nil || count < 1 || (policy != "skip" && policy != "once") {
				return false, nil
			}
		} else if src != schedule {
			return false, nil
		}
		return listContains(root+"/pipeline-schedules", "schedules", schedule)
	case "webhook":
		if src != vfString(p, "webhook_id") {
			return false, nil
		}
		return listContains(root+"/pipeline-webhooks", "webhooks", src)
	case "automation_enqueue_failed":
		return listContains("/api/v1/automations", "automations", vfString(p, "automation_id"))
	case "backup_incident":
		incident := vfString(p, "incident_id")
		plan := vfString(p, "plan_id")
		if plan == "" || vfString(vfObject(vfObject(p, "retry"), "body"), "plan_id") != plan {
			return false, nil
		}
		rows, e := v.list("/api/v1/admin/instance/backups/incidents?limit=500", "data")
		return vfString(vfFind(rows, "id", incident), "plan_id") == plan, e
	case "hire":
		agent := vfString(p, "agent_id")
		return objectMatches("/api/v1/agents/"+url.PathEscape(agent), "id", agent)
	case "skill_proposal":
		crew, file := vfString(p, "crew_id"), vfString(p, "file_name")
		if crew == "" || file == "" || path.Base(file) != file || src != "skillprop:"+crew+":"+file {
			return false, nil
		}
		if vfString(detail, "state") == "resolved" {
			return v.skillDecision(detail, crew, file)
		}
		rows, e := v.list("/api/v1/skills/proposed?crew_id="+url.QueryEscape(crew), "proposals")
		return vfFind(rows, "file_name", file) != nil, e
	case "artifact_creation_held":
		return vfString(p, "crew_id") != "" && vfString(p, "autonomy_level") != "" && vfString(detail, "target_role") == "ADMIN", nil
	case "system_notice":
		return src == "audit_verified:"+vfString(p, "verification_id")+":"+vfString(detail, "target_user_id"), nil
	case "keeper_access_request":
		return vfString(p, "request_id") != "" && vfString(p, "agent_id") != "" && vfString(p, "credential_id") != "", nil
	case "digest":
		return src == "digest:"+v.ws, nil
	}
	return true, nil
}

func (v *datasetVerifier) mentionSource(room string) (bool, error) {
	if room == "" || v.owner == "" {
		return false, nil
	}
	path := "/api/v1/conversations/" + url.PathEscape(room)
	target, e := v.object(path)
	if e != nil || vfString(target, "id") != room {
		return false, e
	}
	var after int64
	for {
		p, e := v.object(fmt.Sprintf("%s/messages?after_sequence=%d&limit=100", path, after))
		if e != nil {
			return false, e
		}
		msgs, ok := vfArray(p["messages"])
		if !ok {
			return false, errors.New("invalid room messages")
		}
		before := after
		for _, m := range msgs {
			if vfString(m, "client_id") == "team-chat-demo-mention-"+v.owner && vfString(m, "conversation_id") == room && vfString(m, "author_user_id") != "" && vfString(m, "author_user_id") != v.owner && strings.HasPrefix(vfString(m, "content"), "@demo@crewship.ai ") {
				return true, nil
			}
			seq, _ := m["sequence"].(float64)
			if int64(seq) > after {
				after = int64(seq)
			}
		}
		if !vfBool(p, "has_more") {
			return false, nil
		}
		if after <= before {
			return false, errors.New("room history did not advance")
		}
	}
}
func (v *datasetVerifier) documentSource(pageID string) (bool, error) {
	if pageID == "" || v.owner == "" || v.lead == "" {
		return false, nil
	}
	chat := verifyScenarioChat(v.ws, v.owner, v.lead, "create-document")
	submission := uuid.NewSHA1(uuid.NameSpaceOID, []byte(chat+"/create")).String()
	rows, e := v.list("/api/v1/chats/"+url.PathEscape(chat)+"/document-results", "results")
	if e != nil {
		return false, e
	}
	for _, r := range rows {
		if vfString(r, "page_id") == pageID && vfString(r, "submission_id") == submission && vfString(r, "agent_id") == v.lead && vfString(r, "on_behalf_of_user_id") == v.owner && vfString(r, "run_id") != "" && vfString(r, "type") == "document" && r["revision"] == float64(0) {
			page, e := v.object("/api/v1/pages/@" + url.PathEscape(pageID))
			return vfString(page, "id") == pageID && vfBool(page, "has_document"), e
		}
	}
	return false, nil
}

func (v *datasetVerifier) skillDecision(card verifyObject, crew, file string) (bool, error) {
	action := vfString(card, "resolved_action")
	actor := vfString(card, "resolved_by_user_id")
	if actor == "" || (action != "approved" && action != "rejected") {
		return false, nil
	}
	typ := "memory.skill_" + action
	seen := map[string]bool{}
	cursor := ""
	for {
		page, e := v.object("/api/v1/journal?entry_type=" + typ + "&crew_id=" + url.QueryEscape(crew) + "&limit=200&cursor=" + url.QueryEscape(cursor))
		if e != nil {
			return false, e
		}
		entries, ok := vfArray(page["entries"])
		if !ok {
			return false, errors.New("invalid skill decision journal")
		}
		for _, entry := range entries {
			if vfString(entry, "entry_type") != typ || vfString(entry, "crew_id") != crew || vfString(entry, "actor_id") != actor || vfString(entry, "actor_type") != "user" {
				continue
			}
			payload := vfObject(entry, "payload")
			if path.Base(vfString(payload, "skill_path")) != file {
				continue
			}
			if action == "rejected" && vfString(payload, "file_name") == file {
				return true, nil
			}
			if action == "approved" && vfString(payload, "skill_id") != "" && vfString(payload, "slug") == vfString(vfObject(card, "payload"), "slug") {
				return true, nil
			}
		}
		cursor = vfString(page, "next_cursor")
		if cursor == "" {
			return false, nil
		}
		if seen[cursor] {
			return false, errors.New("skill decision cursor repeated")
		}
		seen[cursor] = true
	}
}
