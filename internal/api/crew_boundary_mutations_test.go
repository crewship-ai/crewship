package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// crewBRows renders every row of the database that names an object of crew B.
// A sibling crew's request must leave this set exactly as it was.
func (rig *crewBoundaryRig) crewBRows(t *testing.T) []string {
	t.Helper()
	var tables []string
	rows, err := rig.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%_fts%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	var out []string
	for _, table := range tables {
		rs, err := rig.db.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			continue
		}
		cols, _ := rs.Columns()
		for rs.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rs.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			line := table
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				line += fmt.Sprintf("|%s=%v", cols[i], v)
			}
			if strings.Contains(line, "-b|") || strings.HasSuffix(line, "-b") || strings.Contains(line, "CRB-1") {
				out = append(out, line)
			}
		}
		rs.Close()
	}
	sort.Strings(out)
	return out
}

func TestCrewBoundary_WritesStayInsideTheCrew(t *testing.T) {
	const ws = "$WS"
	for _, probe := range []struct {
		name, method, path, body string
		owner                    int // what the owning crew gets; 0 means success
	}{
		{name: "issue status", method: "PATCH", path: "/issues/CRB-1", body: `{"workspace_id":"$WS","agent_id":"$AGENT","status":"IN_PROGRESS"}`},
		{name: "issue comment", method: "POST", path: "/issues/CRB-1/comments", body: `{"workspace_id":"$WS","agent_id":"$AGENT","body":"x"}`},
		{name: "chat title", method: "PATCH", path: "/chats/chat-b/title", body: `{"title":"x"}`},
		{name: "chat counter", method: "PATCH", path: "/chats/chat-b/message-count", body: `{"delta":1}`},
		{name: "new chat for a sibling's agent", method: "POST", path: "/chats", body: `{"chat_id":"chat-new","agent_id":"agent-b","workspace_id":"$WS"}`},
		{name: "run for a sibling's agent", method: "POST", path: "/runs", body: `{"id":"run-new","agent_id":"agent-b","chat_id":"chat-b","workspace_id":"$WS"}`, owner: 503},
		{name: "start mission", method: "POST", path: "/missions/mission-b/start", body: `{"workspace_id":"$WS"}`},
		{name: "create mission", method: "POST", path: "/missions", body: `{"title":"x","lead_agent_id":"agent-b","crew_id":"crew-b","workspace_id":"$WS","tasks":[]}`},
		{name: "credential status", method: "PATCH", path: "/credentials/credential-b", body: `{"status":"REVOKED"}`, owner: 403},
		{name: "confidence", method: "POST", path: "/report-confidence", body: `{"agent_id":"agent-b","crew_id":"$CREW","workspace_id":"$WS","chat_id":"chat-b","confidence":0.1,"reason":"x"}`, owner: 404},
		{name: "assignment from a sibling's chat", method: "POST", path: "/assignments", body: `{"target_slug":"$AGENT","task":"x","crew_id":"$CREW","workspace_id":"$WS","chat_id":"chat-b"}`, owner: 400},
		{name: "message as the sibling", method: "POST", path: "/crew-messages", body: `{"from_crew_id":"crew-b","to_crew_id":"$CREW","from_agent_id":"agent-b","workspace_id":"$WS","content":"x"}`, owner: 403},
		{name: "message without a link", method: "POST", path: "/crew-messages", body: `{"from_crew_id":"$CREW","to_crew_id":"crew-b","workspace_id":"$WS","content":"x"}`, owner: 403},
		{name: "hire into the sibling", method: "POST", path: "/agents/hire?workspace_id=$WS", body: `{"crew_id":"crew-b","template_slug":"x","reason":"x"}`, owner: 404},
		{name: "agent in the sibling", method: "POST", path: "/agents", body: `{"workspace_id":"$WS","crew_id":"crew-b","name":"New","slug":"new-b","caller_agent_id":"$AGENT"}`},
		{name: "attach to a sibling's issue", method: "POST", path: "/issues/CRB-1/attachments", body: `{"workspace_id":"$WS","agent_id":"$AGENT","filename":"a.txt","content":"eA=="}`, owner: 503},
	} {
		t.Run(probe.name, func(t *testing.T) {
			rig := newCrewBoundaryRig(t)
			if strings.Contains(probe.name, "title") {
				if _, err := rig.db.Exec(`UPDATE chats SET title = '' WHERE id = 'chat-b'`); err != nil {
					t.Fatal(err)
				}
			}
			send := func(crew string) (int, string) {
				rep := strings.NewReplacer(ws, rig.ws, "$CREW", crew, "$AGENT", strings.Replace(crew, "crew", "agent", 1))
				rr := rig.call(crew, probe.method, "/api/v1/internal"+rep.Replace(probe.path), rep.Replace(probe.body))
				return rr.Code, rr.Body.String()
			}
			before := rig.crewBRows(t)
			code, body := send("crew-a")
			time.Sleep(150 * time.Millisecond) // asynchronous journal writes
			after := rig.crewBRows(t)
			if code < http.StatusBadRequest {
				t.Errorf("crew A was let through: %d %s", code, fenceTrim(body))
			}
			seen := map[string]bool{}
			for _, l := range before {
				seen[l] = true
			}
			for _, l := range after {
				if !seen[l] {
					t.Errorf("crew B row written by crew A (%d): %s", code, fenceTrim(l))
				}
			}
			if strings.Contains(body, crewBoundaryMarker) {
				t.Errorf("answer carries crew B data: %s", fenceTrim(body))
			}
			code, body = send("crew-b")
			// The owning crew passes the crew check: it succeeds, or stops at
			// something this rig does not set up.
			if ok := code < http.StatusBadRequest; (probe.owner == 0 && !ok) || (probe.owner != 0 && code != probe.owner) {
				t.Errorf("owning crew got %d, want %d: %s", code, probe.owner, fenceTrim(body))
			}
		})
	}
}
