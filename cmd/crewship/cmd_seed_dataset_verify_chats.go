package main

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
)

func verifyScenarioChat(ws, owner, agent, scenario string) string {
	h := sha256.Sum256([]byte("full-chat-v1/" + ws + "/" + owner + "/" + agent + "/" + scenario))
	return fmt.Sprintf("c%x", h[:12])
}

var verifyChatKinds = []string{"chat.reply", "chat.tool", "chat.ask-answered", "chat.interrupted", "chat.sheet", "chat.shared", "ops.direct-share", "memory.recall"}

func (v *datasetVerifier) chats() {
	docs, err := v.list("/api/v1/memory/export?agent_slug=alex&crew_id="+url.QueryEscape(v.crew), "documents")
	var paths []string
	for _, d := range docs {
		if strings.Contains(vfString(d, "body"), "Jantar47") && vfString(d, "path") != "" {
			paths = append(paths, v.crew)
			break
		}
	}
	v.evidence("memory.record", err, paths...)
	v.row("chat.ask-pending", "POLICY")
	v.rows[len(v.rows)-1].detail = "pending ask form is not persisted by the product"
	areas := append([]string(nil), verifyChatKinds...)
	for _, a := range seeddata.ActiveAgents() {
		areas = append(areas, "chat.handoff."+a.Slug)
	}
	if v.owner == "" || v.actor != v.owner {
		for _, k := range areas {
			v.row(k, "POLICY")
		}
		return
	}
	agents, e := v.list("/api/v1/agents?limit=500", "agents", "data")
	hits := map[string][]string{}
	errs := map[string]error{}
	for _, a := range seeddata.ActiveAgents() {
		agent := vfString(vfFind(agents, "slug", a.Slug), "id")
		if agent == "" {
			continue
		}
		if a.Slug == "alex" {
			v.lead = agent
		}
		base := "/api/v1/agents/" + url.PathEscape(agent) + "/chats"
		for offset := 0; ; offset += 100 {
			chats, readErr := v.list(fmt.Sprintf("%s?limit=100&offset=%d", base, offset), "chats")
			if readErr != nil {
				for _, area := range areas {
					errs[area] = readErr
				}
				break
			}
			for _, chat := range chats {
				id := vfString(chat, "id")
				if !vfBool(chat, "created_by_caller") || id == "" || vfString(chat, "agent_id") != agent {
					continue
				}
				messages, readErr := v.list("/api/v1/chats/"+url.PathEscape(id)+"/messages?limit=500", "messages")
				if readErr != nil {
					for _, area := range areas {
						errs[area] = readErr
					}
					continue
				}
				kinds := verifyTranscriptKinds(messages)
				for k, matched := range kinds {
					if k == "chat.ask-answered" && (a.Slug != "casey" || id != verifyScenarioChat(v.ws, v.owner, agent, "form-delivery")) {
						continue
					}
					if k == "memory.recall" && id != verifyScenarioChat(v.ws, v.owner, agent, "memory-recall") {
						continue
					}
					if k == "chat.sheet" && id != verifyScenarioChat(v.ws, v.owner, agent, "sheet-quote") {
						continue
					}
					if matched {
						hits[k] = append(hits[k], id)
					}
				}
				if kinds["chat.reply"] && id == verifyScenarioChat(v.ws, v.owner, agent, a.Slug+"-handoff") {
					hits["chat.handoff."+a.Slug] = append(hits["chat.handoff."+a.Slug], id)
				}
				if a.Slug != "alex" || id != verifyDispatchChat(v.ws, agent) {
					continue
				}
				grants, shareErr := v.list(base+"/"+url.PathEscape(id)+"/shares", "shares")
				if shareErr != nil {
					errs["ops.direct-share"] = shareErr
					errs["chat.shared"] = shareErr
				}
				for _, g := range grants {
					expiry, _ := time.Parse(time.RFC3339Nano, vfString(g, "expires_at"))
					if vfString(g, "chat_id") == id && vfString(g, "agent_id") == agent && vfString(g, "workspace_id") == v.ws && vfString(g, "issued_by_user_id") == v.owner && vfString(g, "revoked_at") == "" && expiry.After(time.Now()) {
						hits["chat.shared"] = append(hits["chat.shared"], id)
						if verifyDispatchText(messages) {
							hits["ops.direct-share"] = append(hits["ops.direct-share"], vfString(g, "id"))
						}
						break
					}
				}
			}
			if len(chats) < 100 {
				break
			}
		}
	}
	for _, k := range areas {
		err := e
		if err == nil && len(hits[k]) == 0 {
			err = errs[k]
		}
		v.evidence(k, err, hits[k]...)
	}
}

func verifyTranscriptKinds(rows []verifyObject) map[string]bool {
	found := map[string]bool{}
	user, asked, sheet, recall := false, false, false, false
	quantity, price := false, false
	for _, m := range rows {
		text := strings.TrimSpace(vfString(m, "content"))
		meta := vfObject(m, "metadata")
		switch vfString(m, "role") {
		case "user":
			user = true
			asked = vfString(vfObject(meta, "ask_submission"), "form_id") == "check-form" && vfString(vfObject(meta, "ask_submission"), "submission_id") != ""
			page := vfObject(meta, "page_context")
			sheet = vfString(page, "slug") == "cenova-nabidka" && vfString(page, "page_id") != "" && vfString(page, "snapshot_at") != ""
			recall = strings.Contains(text, "interní označení") && !strings.Contains(text, "Jantar47")
		case "assistant":
			if user && text != "" {
				found["chat.reply"] = true
				if asked && strings.Contains(text, "FORM-103") {
					found["chat.ask-answered"] = true
					asked = false
				}
				if recall && strings.Contains(text, "Jantar47") {
					found["memory.recall"] = true
				}
				if sheet {
					answer := strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "").Replace(strings.TrimSuffix(text, "."))
					quantity = quantity || answer == "LicenceCrewshipTeam:25kusů"
					price = price || answer == "LicenceCrewshipTeam:2500Kč"
				}
			}
			parts, _ := vfArray(m["parts"])
			for _, p := range parts {
				switch vfString(p, "type") {
				case "tool_call":
					found["chat.tool"] = vfString(p, "tool_name") != "" || found["chat.tool"]
				case "interrupted", "cancelled":
					found["chat.interrupted"] = true
				}
			}
			if status := vfString(m, "status"); status == "interrupted" || status == "cancelled" || status == "streaming" {
				found["chat.interrupted"] = true
			}
		}
	}

	found["chat.sheet"] = quantity && price
	return found
}

func verifyDispatchChat(ws, agent string) string {
	sum := sha256.Sum256([]byte("dispatch-share-v1/" + ws + "/" + agent))
	return fmt.Sprintf("c%x", sum[:12])
}
func verifyDispatchText(rows []verifyObject) bool {
	var user, reply int
	for _, r := range rows {
		text := strings.TrimSpace(vfString(r, "content"))
		switch vfString(r, "role") {
		case "user":
			if text != "Reply with exactly this sentence and nothing else: Dispatch receipt confirmed." {
				return false
			}
			user++
		case "assistant":
			if text == "" {
				continue
			}
			if user != 1 || text != "Dispatch receipt confirmed." {
				return false
			}
			reply++
		}
	}
	return user == 1 && reply == 1
}
