package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"time"
)

// Follow only demo-owned gates. A different pending approval must not satisfy
// this check or hide the expiry of the original gate.
func (v *datasetVerifier) verifyToolGates(listErr error) {
	const key = "inbox.gate.tool_call"
	if listErr != nil {
		v.evidence(key, listErr)
		return
	}
	if v.owner == "" || v.actor != v.owner {
		v.row(key, "POLICY")
		return
	}
	crews, err := v.list("/api/v1/crews?limit=500", "crews")
	if err != nil {
		v.evidence(key, err)
		return
	}
	crew := vfFind(crews, "slug", "demo-dispatch-approvals")
	agents, err := v.list("/api/v1/agents?limit=500", "agents")
	if err != nil {
		v.evidence(key, err)
		return
	}
	agent := vfFind(agents, "slug", "dispatch-review-clerk")
	crewID, agentID := vfString(crew, "id"), vfString(agent, "id")
	if !verifySafeID.MatchString(crewID) || !verifySafeID.MatchString(agentID) || vfString(agent, "crew_id") != crewID || vfString(crew, "workspace_id") != v.ws || vfString(agent, "workspace_id") != v.ws || vfString(crew, "description") != producerMarker || vfString(agent, "description") != producerMarker {
		v.row(key, "MISSING")
		return
	}
	for _, copy := range []string{"open", "history"} {
		area := key
		if copy == "history" {
			area += ".history"
		}
		status, id, err := v.gateGeneration(crewID, agentID, copy, time.Now())
		if err != nil {
			v.evidence(area, err)
			continue
		}
		v.row(area, status, id)
		if status == "POLICY" {
			v.rows[len(v.rows)-1].detail = "approval gates expire after 60 min (product default)"
		}
	}
}

func (v *datasetVerifier) gateGeneration(crew, agent, copy string, now time.Time) (string, string, error) {
	seen := map[string]bool{}
	expired := ""
	for {
		sum := sha256.Sum256([]byte(v.ws + "/" + agent + "/dispatch-gate/" + copy))
		chat := "c" + hex.EncodeToString(sum[:12])
		chats, err := v.list("/api/v1/agents/"+url.PathEscape(agent)+"/chats?chat_id="+chat, "chats")
		if err != nil {
			return "", "", err
		}
		if len(chats) == 0 && expired != "" {
			return "POLICY", expired, nil
		}
		room := vfFind(chats, "id", chat)
		if vfString(room, "agent_id") != agent || vfString(room, "workspace_id") != v.ws || !vfBool(room, "created_by_caller") {
			return "MISSING", "", nil
		}
		status, id, err := v.gateDisposition(crew, agent, chat, now)
		if err != nil {
			return "", "", err
		}
		switch {
		case copy == "history" && status == "rejected", copy != "history" && status == "pending":
			return "OK", id, nil
		case copy != "history" && status == "expired" && !seen[id]:
			seen[id] = true
			expired, copy = id, "open/after/"+id
		default:
			return "MISSING", "", nil
		}
	}
}

func (v *datasetVerifier) gateDisposition(crew, agent, chat string, now time.Time) (string, string, error) {
	page, err := v.object(chatDecisionListPath(chat) + "?limit=100")
	if err != nil {
		return "", "", err
	}
	refs, ok := vfArray(page["refs"])
	if !ok || len(refs) != 1 || vfBool(page, "has_more") || !vfBool(page, "snapshot_complete") {
		return "", "", nil
	}
	ref := refs[0]
	decision := vfObject(ref, "decision")
	src := vfObject(decision, "source")
	anchor := vfObject(ref, "anchor")
	id, run, trigger := vfString(src, "id"), vfString(anchor, "run_id"), vfString(anchor, "trigger_message_id")
	if vfString(src, "type") != "run_approval" || vfString(src, "version") == "" || !verifySafeID.MatchString(id) || !verifySafeID.MatchString(run) || trigger == "" {
		return "", "", nil
	}
	transcript, err := v.object("/api/v1/chats/" + chat + "/messages?limit=500")
	if err != nil {
		return "", "", err
	}
	messages, ok := vfArray(transcript["messages"])
	if !ok || len(messages) >= 500 {
		return "", "", nil
	}
	users := 0
	for _, m := range messages {
		if vfString(m, "role") == "user" {
			if vfString(m, "id") != trigger || vfString(m, "content") != gatePrompt {
				return "", "", nil
			}
			users++
		}
	}
	if users != 1 {
		return "", "", nil
	}
	r, err := v.object("/api/v1/runs/" + url.PathEscape(run))
	if err != nil {
		return "", "", err
	}
	if vfString(r, "id") != run || vfString(r, "kind") != "agent" || vfString(r, "chat_id") != chat || vfString(r, "agent_id") != agent || vfString(r, "workspace_id") != v.ws {
		return "", "", nil
	}
	approval, err := v.object("/api/v1/approvals/" + url.PathEscape(id))
	if err != nil {
		return "", "", err
	}
	if vfString(approval, "id") != id || vfString(approval, "kind") != "tool_call" || vfString(approval, "agent_id") != agent || vfString(approval, "crew_id") != crew || vfString(approval, "workspace_id") != v.ws {
		return "", "", nil
	}
	state := vfString(decision, "status")
	status := vfString(approval, "status")
	created, e1 := time.Parse(time.RFC3339Nano, vfString(approval, "created_at"))
	deadline, e2 := time.Parse(time.RFC3339Nano, vfString(approval, "timeout_at"))
	expires, e3 := time.Parse(time.RFC3339Nano, vfString(decision, "expires_at"))
	defaultDeadline := e1 == nil && e2 == nil && e3 == nil && deadline.Equal(expires) && deadline.Sub(created) == time.Hour
	switch {
	case state == "pending" && status == "pending" && defaultDeadline && now.Before(deadline):
	case state == "rejected" && status == "denied":
	case state == "expired" && (status == "timeout" || status == "pending") && defaultDeadline && !now.Before(deadline):
	default:
		return "", "", nil
	}
	return state, id, nil
}
