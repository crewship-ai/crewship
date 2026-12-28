package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Chat text recorded in the journal follows the chat's own audience on every
// journal read, while run metadata and machine work stay workspace-wide.
func TestJournalChatContentFollowsChatAudience(t *testing.T) {
	h, owner, ws, _ := newJournalHandlerTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []struct{ id, role string }{{"u-author", "MEMBER"}, {"u-other", "MEMBER"}, {"u-viewer", "VIEWER"}, {"u-manager", "MANAGER"}, {"u-admin", "ADMIN"}} {
		exec(`INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, u.id, u.id+"@example.com", u.id)
		exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+u.id, ws, u.id, u.role)
	}
	exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('jc-agent',?,'Agent','jc-agent')`, ws)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('jc-private',?,'jc-agent','u-author','private')`, ws)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,visibility,origin) VALUES('jc-routine',?,'jc-agent','private','ROUTINE')`, ws)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,visibility) VALUES('jc-orphan',?,'jc-agent','private')`, ws)

	entry := func(id, kind, chat string) {
		t.Helper()
		refs := `{}`
		if chat != "" {
			refs = `{"chat_id":"` + chat + `"}`
		}
		exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,?,'agent',?,?,?)`,
			id, ws, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), kind, "zebra "+id, `{"content":"zebra text"}`, refs)
	}
	entry("reply", "chat.agent_response", "jc-private")
	entry("output", "exec.output_chunk", "jc-private")
	entry("run", "run.started", "jc-private")
	entry("routine", "exec.output_chunk", "jc-routine")
	entry("nochat", "exec.output_chunk", "")
	entry("deleted", "chat.agent_response", "jc-gone")
	entry("orphan", "chat.agent_response", "jc-orphan")

	// Everybody sees that the run started, but not in which chat, so a search
	// does not find it for people outside that chat.
	h = NewJournalHandler(auditedReaderDB(t, h.db), h.logger, h.journal)
	everyone := "run"
	all := everyone + " reply output deleted orphan routine nochat"
	// An entry that does not say whose text it holds, or whose chat names
	// neither its author nor its run, is read like a deleted one: by those who
	// look after the workspace.
	for _, tc := range []struct{ user, role, want string }{
		{owner, "OWNER", all},
		{"u-admin", "ADMIN", all},
		{"u-author", "MEMBER", everyone + " reply output"},
		{"u-other", "MEMBER", everyone},
		{"u-manager", "MANAGER", all},
		{"u-viewer", "VIEWER", everyone},
	} {
		t.Run(tc.user, func(t *testing.T) {
			want := map[string]bool{}
			for _, id := range strings.Fields(tc.want) {
				want[id] = true
			}
			for _, path := range []string{"/api/v1/journal", "/api/v1/journal?q=zebra"} {
				rr := httptest.NewRecorder()
				h.List(rr, withWorkspaceUser(httptest.NewRequest(http.MethodGet, path, nil), tc.user, ws, tc.role))
				var body struct {
					Entries []struct {
						ID string `json:"id"`
					} `json:"entries"`
				}
				if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
					t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
				}
				got := map[string]bool{}
				for _, e := range body.Entries {
					got[e.ID] = true
				}
				for _, id := range strings.Fields(all) {
					wanted := want[id]
					if id == "run" && strings.Contains(path, "q=") {
						wanted = want["reply"]
					}
					if got[id] != wanted {
						t.Errorf("%s: entry %q visible=%v, want %v", path, id, got[id], wanted)
					}
				}
			}
			rr := httptest.NewRecorder()
			h.Count(rr, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/journal/count", nil), tc.user, ws, tc.role))
			var count struct {
				Total int `json:"total"`
			}
			if json.Unmarshal(rr.Body.Bytes(), &count) != nil || count.Total != len(want) {
				t.Errorf("count = %s, want %d", rr.Body.String(), len(want))
			}
			for _, id := range strings.Fields(all) {
				req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/journal/"+id, nil), tc.user, ws, tc.role)
				req.SetPathValue("id", id)
				rr := httptest.NewRecorder()
				h.Get(rr, req)
				wantCode := http.StatusNotFound
				if want[id] {
					wantCode = http.StatusOK
				}
				if rr.Code != wantCode {
					t.Errorf("get %q = %d, want %d", id, rr.Code, wantCode)
				}
			}
		})
	}
}

// The live stream applies the same audience to the initial replay and to
// entries written after the client subscribed.
func TestJournalStreamChatContentFollowsChatAudience(t *testing.T) {
	for _, tc := range []struct {
		user string
		want bool
	}{{"js-author", true}, {"js-other", false}} {
		t.Run(tc.user, func(t *testing.T) {
			h, _, ws, emitter := newJournalHandlerTest(t)
			notifier := &authorityStreamEmitter{emitRecorder: emitter, notify: make(chan struct{})}
			h.journal = notifier
			for _, u := range []string{"js-author", "js-other"} {
				execOrFatal(t, h.db, `INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, u, u+"@example.com", u)
				execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+u, ws, u)
			}
			execOrFatal(t, h.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('js-agent',?,'Agent','js-agent')`, ws)
			execOrFatal(t, h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('js-private',?,'js-agent','js-author','private')`, ws)
			reply := func(id string, at time.Time) {
				execOrFatal(t, h.db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'chat.agent_response','agent','reply','{}','{"chat_id":"js-private"}')`,
					id, ws, at.UTC().Format("2006-01-02T15:04:05.000Z"))
			}
			now := time.Now().UTC()
			seedJournalRow(t, h, "stream-run", ws, string(journal.EntryRunStarted), "info", "run", now.Add(-2*time.Minute))
			reply("stream-replayed", now.Add(-time.Minute))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			req := withWorkspaceUser(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/journal/stream", nil), tc.user, ws, "MEMBER")
			rec := httptest.NewRecorder()
			first := true
			h.Stream(&authorityStreamWriter{ResponseRecorder: rec, afterFlush: func() {
				if !first {
					cancel()
					return
				}
				first = false
				reply("stream-live", now.Add(time.Second))
				seedJournalRow(t, h, "stream-later-run", ws, string(journal.EntryRunStarted), "info", "run", now.Add(2*time.Second))
				close(notifier.notify)
			}}, req)
			body := rec.Body.String()
			for _, id := range []string{"stream-run", "stream-later-run"} {
				if !strings.Contains(body, id) {
					t.Errorf("run metadata %q missing from stream", id)
				}
			}
			for _, id := range []string{"stream-replayed", "stream-live"} {
				if strings.Contains(body, id) != tc.want {
					t.Errorf("entry %q visible=%v, want %v", id, !tc.want, tc.want)
				}
			}
		})
	}
}
