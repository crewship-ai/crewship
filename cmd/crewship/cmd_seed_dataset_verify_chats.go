package main

import (
	"crypto/sha256"
	"errors"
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
	var paths, entries []string
	for _, d := range docs {
		path := vfString(d, "path")
		if path != "" && vfString(d, "body") != "" {
			entries = append(entries, verifyMemoryID(v.crew, path))
		}
		if strings.Contains(vfString(d, "body"), "Jantar47") && path != "" {
			paths = append(paths, verifyMemoryID(v.crew, path))
		}
	}
	v.evidence("memory.entries", err, entries...)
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
	sheetPage, sheetErr := v.object("/api/v1/pages/cenova-nabidka")
	sheetID := vfString(sheetPage, "id")
	hits := map[string][]string{}
	errs := map[string]error{}
	sheetClosed := errors.New("Sheet app closed on this instance")
	if errors.Is(sheetErr, datasetHTTPStatus(404)) {
		status, err := v.object("/api/v1/documents/status")
		if err == nil && status["gridcraft_native"] == false && vfString(vfObject(status, "applications"), "gridcraft") == "closed" {
			sheetErr = sheetClosed
		} else {
			sheetErr = errors.New("required Sheet page is unavailable")
		}
	}
	errs["chat.sheet"] = sheetErr
	errs["chat.tool"] = sheetErr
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
				kinds := verifyTranscriptKinds(messages, sheetID)
				if id == verifyScenarioChat(v.ws, v.owner, agent, "interrupted-dispatch") {
					stopped, e := v.stoppedChat(messages, agent, id, "Připrav pracovní přehled expedice ve třech krocích. Jde o ukázku přerušení práce. Neměň žádné soubory ani údaje.")
					if e != nil {
						errs["chat.interrupted"] = e
					}
					kinds["chat.interrupted"] = stopped
				}
				for k, matched := range kinds {
					if k == "chat.ask-answered" && (a.Slug != "casey" || id != verifyScenarioChat(v.ws, v.owner, agent, "form-delivery")) {
						continue
					}
					if k == "memory.recall" && id != verifyScenarioChat(v.ws, v.owner, agent, "memory-recall") {
						continue
					}
					if (k == "chat.sheet" || k == "chat.tool") && id != verifyScenarioChat(v.ws, v.owner, agent, "sheet-quote") {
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
						complete, err := v.completedDispatch(messages, agent)
						if err != nil {
							errs["ops.direct-share"] = err
						}
						if complete {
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
		if err == sheetClosed {
			v.row(k, "PREREQ")
			v.rows[len(v.rows)-1].detail = sheetClosed.Error()
			continue
		}
		v.evidence(k, err, hits[k]...)
	}
}

func verifyTranscriptKinds(rows []verifyObject, sheetID string) map[string]bool {
	found := map[string]bool{}
	user, asked, sheet, recall := false, false, false, false
	quantity, price := false, false
	for _, m := range rows {
		text := strings.TrimSpace(vfString(m, "content"))
		meta := vfObject(m, "metadata")
		switch vfString(m, "role") {
		case "user":
			user = true
			asked = vfString(vfObject(meta, "ask_submission"), "form_id") == "check-form" && vfString(vfObject(meta, "ask_submission"), "submission_id") != "" && vfString(vfObject(vfObject(meta, "ask_submission"), "values"), "record") == "FORM-103"
			page := vfObject(meta, "page_context")
			sheet = vfString(page, "slug") == "cenova-nabidka" && sheetID != "" && vfString(page, "page_id") == sheetID && vfString(page, "snapshot_at") != ""
			recall = strings.Contains(text, "interní označení") && !strings.Contains(text, "Jantar47")
		case "assistant":
			if user && text != "" {
				found["chat.reply"] = true
				if asked && vfString(m, "run_id") != "" && strings.Contains(text, "FORM-103") {
					found["chat.ask-answered"] = true
					asked = false
				}
				if recall && strings.Contains(text, "Jantar47") {
					found["memory.recall"] = true
				}
				if sheet && vfString(m, "run_id") != "" {
					answer := strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "").Replace(strings.TrimSuffix(text, "."))
					quantity = quantity || answer == "LicenceCrewshipTeam:25kusů"
					price = price || answer == "LicenceCrewshipTeam:2500Kč"
					if (answer == "LicenceCrewshipTeam:25kusů" || answer == "LicenceCrewshipTeam:2500Kč") && verifyCompletedChatTool(m) {
						found["chat.tool"] = true
					}
				}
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

const verifyDispatchPrompt = "Reply with exactly this sentence and nothing else: Dispatch receipt confirmed."
const verifyDispatchSummary = "Summarize the demo dispatch receipt in one short sentence. Reply with exactly: Dispatch receipt confirmed. Return plain text without tools."

// Only text parts are public. A flattened content field is authoritative
// solely for a legacy message with no parts.
func verifyPublicText(m verifyObject) string {
	parts, _ := vfArray(m["parts"])
	if len(parts) == 0 {
		return vfString(m, "content")
	}
	var b strings.Builder
	for _, p := range parts {
		if vfString(p, "type") == "text" {
			b.WriteString(vfString(p, "content"))
		}
	}
	return b.String()
}
func verifyDispatchRunID(rows []verifyObject) string {
	if len(rows) < 2 || vfString(rows[0], "role") != "user" || verifyPublicText(rows[0]) != verifyDispatchPrompt {
		return ""
	}
	turns := rows[1:]
	if len(rows) == 4 {
		failedParts, _ := vfArray(rows[1]["parts"])
		if vfString(rows[1], "role") != "assistant" || len(failedParts) == 0 || vfString(failedParts[len(failedParts)-1], "type") != "error" || verifyPublicText(rows[1]) != "" || vfString(rows[2], "role") != "user" || verifyPublicText(rows[2]) != verifyDispatchSummary {
			return ""
		}
		turns = rows[3:]
		for _, m := range []verifyObject{rows[0], rows[2], rows[3]} {
			parts, _ := vfArray(m["parts"])
			for _, p := range parts {
				if vfString(p, "type") != "text" {
					return ""
				}
			}
		}
	}
	var run string
	for _, m := range turns {
		if vfString(m, "role") != "assistant" {
			return ""
		}
		parts, _ := vfArray(m["parts"])
		pending := map[string]bool{}
		paired := false
		for _, p := range parts {
			id := vfString(p, "tool_id")
			switch vfString(p, "type") {
			case "error":
				return ""
			case "tool_call":
				if id == "" || pending[id] {
					return ""
				}
				pending[id] = true
			case "tool_result":
				if !pending[id] || vfBool(vfObject(p, "metadata"), "is_error") {
					return ""
				}
				delete(pending, id)
				paired = true
			}
		}
		text := strings.TrimSpace(verifyPublicText(m))
		if len(pending) > 0 || text != "" && text != "Dispatch receipt confirmed." {
			return ""
		}
		if !paired && text == "" {
			continue
		}
		if run != "" || vfString(m, "run_id") == "" {
			return ""
		}
		run = vfString(m, "run_id")
	}
	return run
}
func (v *datasetVerifier) completedDispatch(rows []verifyObject, agent string) (bool, error) {
	id := verifyDispatchRunID(rows)
	if id == "" {
		return false, nil
	}
	run, e := v.object("/api/v1/runs/" + url.PathEscape(id))
	exit := run["exit_code"]
	return e == nil && vfString(run, "id") == id && vfString(run, "agent_id") == agent && vfString(run, "status") == "COMPLETED" && (exit == nil || exit == float64(0)), e
}
func (v *datasetVerifier) stoppedChat(rows []verifyObject, agent, chat, prompt string) (bool, error) {
	users := 0
	for _, m := range rows {
		if vfString(m, "role") == "user" {
			users++
			if verifyPublicText(m) != prompt {
				return false, nil
			}
		}
	}
	if users != 1 {
		return false, nil
	}
	for n := 1; ; n++ {
		page, e := v.object(fmt.Sprintf("/api/v1/runs?agent_id=%s&limit=100&page=%d", url.QueryEscape(agent), n))
		if e != nil {
			return false, e
		}
		runs, ok := vfArray(page["data"])
		if !ok {
			return false, fmt.Errorf("invalid runs page")
		}
		for _, r := range runs {
			if vfString(r, "agent_id") == agent && vfString(r, "chat_id") == chat && vfString(r, "kind") == "agent" {
				return vfString(r, "status") == "CANCELLED", nil
			}
		}
		pages, ok := vfObject(page, "pagination")["total_pages"].(float64)
		if !ok {
			return false, fmt.Errorf("missing run pagination")
		}
		if n >= int(pages) {
			return false, nil
		}
	}
}

func verifyCompletedChatTool(m verifyObject) bool {
	parts, _ := vfArray(m["parts"])
	calls := map[string]bool{}
	for _, p := range parts {
		meta := vfObject(p, "metadata")
		id := vfString(p, "tool_id")
		if id == "" {
			id = vfString(meta, "tool_id")
		}
		switch vfString(p, "type") {
		case "tool_call":
			if id != "" {
				calls[id] = true
			}
		case "tool_result":
			if use := vfString(meta, "tool_use_id"); use != "" {
				id = use
			}
			if calls[id] && !vfBool(meta, "is_error") {
				return true
			}
		}
	}
	return false
}

func verifyMemoryID(crew, path string) string {
	// The export exposes document paths as keys. Report a stable digest so nested
	// paths count normally and user-chosen filenames never enter the report.
	sum := sha256.Sum256([]byte(crew + "/alex/" + path))
	return fmt.Sprintf("mem-%x", sum[:12])
}
