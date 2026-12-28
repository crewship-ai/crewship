package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

const (
	cardShown = "text"
	cardLink  = "link"
	cardNone  = "none"
)

// A card or a message with the words of a run shows them to those who may read
// the run now without a role. Whoever reads it through a role gets the link, and
// everybody else, guests included, a general sentence. The rows are written the
// way 0.1.0-rc.5 wrote them, which looked at nobody.
func TestInboxTextOfARunFollowsItsReaders(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	seedStepWork(t, rig, "open", "ra-schedule")
	db := rig.h.db
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('as-chat',?,?,?,'sw-worker','task','COMPLETED')`, rig.workspace, rig.chat, rig.agent)
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('ra-guest','ra-guest@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m-guest',?,'ra-guest','MEMBER','restricted')`, rig.workspace)

	private := map[string]string{"author": cardShown, "ra-participant": cardShown, "ra-owner": cardLink, "ra-admin": cardLink, "ra-manager": cardLink, "ra-member": cardNone, "ra-viewer": cardNone, "ra-guest": cardNone}
	shared, unknown, addressed := map[string]string{}, map[string]string{}, map[string]string{}
	for who := range private {
		shared[who], unknown[who], addressed[who] = cardShown, cardNone, cardShown
	}
	shared["ra-guest"] = cardNone

	ask := func(run string) string {
		return fmt.Sprintf(`{"who_can_act":["role:MANAGER"],"context":{"run":%q,"issue":"MARK"}}`, run)
	}
	note := func(run string) string {
		return fmt.Sprintf(`{"subkind":"routine_update","pipeline_run_id":%q,"step_id":"MARK"}`, run)
	}
	cards := map[string]struct {
		kind, source, payload, target string // target is "each" for a row per reader
		sees                          map[string]string
		run                           string
	}{
		"private":        {"run_needs_human", rig.run, ask(rig.run), "", private, rig.run},
		"shared":         {"run_needs_human", "ra-manual", ask("ra-manual"), "", shared, ""},
		"joined":         {"run_needs_human", "ra-schedule", ask(rig.run), "", private, rig.run},
		"unnamed":        {"run_needs_human", "no-context", `{}`, "", unknown, ""},
		"broken":         {"run_needs_human", "no-payload", `{`, "", unknown, ""},
		"gone":           {"run_needs_human", "gone-run", ask("gone-run"), "", unknown, ""},
		"work in a chat": {"run_needs_human", "as-chat", ask("as-chat"), "", private, "as-chat"},
		"open work":      {"run_needs_human", "as-open", ask("as-open"), "", shared, ""},
		"note":           {"message", rig.run + ":tell", note(rig.run), "", private, rig.run},
		"shared note":    {"message", "ra-manual:tell", note("ra-manual"), "", shared, ""},
		"for one":        {"message", "ra-manual:told", note("ra-manual"), "each", addressed, ""},
		"other key":      {"message", rig.run + ":swap", note("ra-manual"), "", unknown, ""},
		"no source":      {"message", rig.run + ":bare", `{"subkind":"routine_update"}`, "", unknown, ""},
		"broken note":    {"message", "ra-manual:broken", `{`, "", unknown, ""},
	}
	ids := func(name, who string) string {
		if cards[name].target == "each" {
			return name + "/" + who
		}
		return name
	}
	for name, c := range cards {
		sender := "pipeline"
		if strings.HasPrefix(c.source, "as-") {
			sender = "agent"
		}
		for who := range private {
			target := ""
			if c.target == "each" {
				target = who
				if who == "author" {
					target = rig.user
				}
			} else if who != "author" {
				continue
			}
			source := c.source
			if target != "" {
				source += ":" + target
			}
			execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,body_md,sender_type,sender_id,sender_name,state,blocking,payload_json,thread_key)
 VALUES(?,?,?,?,NULLIF(?,''),'MARK title','MARK body',?,'MARK-sender','MARK name','unread',1,?,'MARK-thread')`, ids(name, who), rig.workspace, c.kind, source, target, sender, c.payload)
		}
	}

	read := readerDB(t, db)
	h := NewInboxHandler(read, newTestLogger(), nil)
	chain := NewChainHandler(read, newTestLogger())
	roles := map[string]string{"author": "MEMBER", "ra-participant": "MEMBER", "ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-member": "MEMBER", "ra-viewer": "VIEWER", "ra-guest": "MEMBER"}
	get := func(f http.HandlerFunc, who, path, id string) string {
		t.Helper()
		user := who
		if who == "author" {
			user = rig.user
		}
		req := withWorkspaceUser(httptest.NewRequest("GET", path, nil), user, rig.workspace, roles[who])
		req.SetPathValue("id", id)
		req.SetPathValue("anchor", id)
		rec := httptest.NewRecorder()
		f(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s for %s: %d %s", path, id, who, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	check := func(sees map[string]string, name, who, where string, raw string) {
		t.Helper()
		var got struct {
			Title   string         `json:"title"`
			Body    string         `json:"body_md"`
			Source  string         `json:"source_id"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		c, want := cards[name], sees[who]
		if want == cardShown {
			if got.Title != "MARK title" || got.Body != "MARK body" {
				t.Errorf("%s, %s of %q: %s", who, where, name, raw)
			}
			return
		}
		inner := strings.ReplaceAll(raw, `"id":"`+ids(name, who)+`"`, "")
		if want == cardLink {
			// The name of the sender stays: a run says it too.
			inner = strings.NewReplacer("MARK name", "", "MARK-sender", "", "MARK-thread", "").Replace(inner)
		}
		if got.Title == "" || got.Body == "" || strings.Contains(inner, "MARK") {
			t.Errorf("%s, %s of %q is not general: %s", who, where, name, raw)
		}
		if strings.Contains(inner, c.source) && c.source != c.run {
			if want != cardLink || !strings.HasPrefix(c.source, c.run) {
				t.Errorf("%s, %s of %q names its source: %s", who, where, name, raw)
			}
		}
		if c.run != "" && strings.Contains(inner, c.run) != (want == cardLink) {
			t.Errorf("%s, %s of %q, link wanted %v: %s", who, where, name, want == cardLink, raw)
		}
	}
	for who := range private {
		var list struct {
			Rows []json.RawMessage `json:"rows"`
		}
		if err := json.Unmarshal([]byte(get(h.List, who, "/api/v1/inbox", "")), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Rows) != len(cards) {
			t.Errorf("%s is shown %d items of %d: an item stays when its text does not", who, len(list.Rows), len(cards))
		}
		byID := map[string]string{}
		for _, row := range list.Rows {
			var id struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(row, &id)
			byID[id.ID] = string(row)
		}
		readable := 0
		for name, c := range cards {
			check(c.sees, name, who, "list", byID[ids(name, who)])
			check(c.sees, name, who, "detail", get(h.Get, who, "/api/v1/inbox/x", ids(name, who)))
			if c.sees[who] == cardShown {
				readable++
			}
			var graph struct{ Nodes []struct{ ID, Label string } }
			if err := json.Unmarshal([]byte(get(chain.Get, who, "/chain", ids(name, who))), &graph); err != nil {
				t.Fatal(err)
			}
			met := false
			for _, node := range graph.Nodes {
				// A chain can lead to other cards. Each follows its own readers.
				for other, card := range cards {
					if node.ID == "inbox:"+ids(other, who) {
						met = met || other == name
						if strings.Contains(node.Label, "MARK") != (card.sees[who] == cardShown) {
							t.Errorf("%s, chain of %q names %q: %s", who, name, other, node.Label)
						}
					}
				}
			}
			if !met {
				t.Errorf("%s, chain of %q leaves the card out", who, name)
			}
		}
		// What an item does not say cannot be found or counted either.
		for _, q := range []string{"q=mark+title", "q=mark+body"} {
			var found inboxListResponse
			var counted inboxCountsResponse
			_ = json.Unmarshal([]byte(get(h.List, who, "/api/v1/inbox?"+q, "")), &found)
			_ = json.Unmarshal([]byte(get(h.Counts, who, "/api/v1/inbox/counts?"+q, "")), &counted)
			facets := 0
			for _, n := range counted.ByAttention {
				facets += n
			}
			if found.Count != readable || counted.Total != readable || facets > readable {
				t.Errorf("%s, %s: found %d, counted %d and %d, may read %d", who, q, found.Count, counted.Total, facets, readable)
			}
		}
	}

	// Somebody who asked for the run and may not read its chat any more.
	execOrFatal(t, db, `DELETE FROM chat_participants WHERE chat_id=? AND user_id='ra-participant'`, rig.chat)
	execOrFatal(t, db, `UPDATE inbox_items SET target_user_id='ra-participant' WHERE id IN ('private','note')`)
	for _, name := range []string{"private", "note"} {
		check(map[string]string{"ra-participant": cardNone}, name, "ra-participant", "detail after leaving the chat", get(h.Get, "ra-participant", "/api/v1/inbox/x", name))
	}
}

// A note handed over with an issue is for members; a guest is told about it.
func TestInboxHandoffNoteForAGuest(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('p','p@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-p',?,'p','MEMBER')`, ws)
	execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,body_md,sender_type,sender_id,state,payload_json)
 VALUES('note',?,'message','issue-work:MARK:op','p','Work handed to you: MARK-1','MARK note','user',?,'unread','{"issue_identifier":"MARK-1","mission_id":"MARK"}')`, ws, owner)
	for _, c := range []struct {
		mode string
		text bool
	}{{"trusted", true}, {"restricted", false}, {"trusted", true}} {
		execOrFatal(t, db, `UPDATE workspace_members SET access_mode=? WHERE id='m-p'`, c.mode)
		h := NewInboxHandler(db, newTestLogger(), nil)
		for name, f := range map[string]http.HandlerFunc{"list": h.List, "detail": h.Get} {
			req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/inbox", nil), "p", ws, "MEMBER")
			req.SetPathValue("id", "note")
			rec := httptest.NewRecorder()
			f(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"note"`) || strings.Contains(rec.Body.String(), "MARK") != c.text {
				t.Errorf("%s as %s: %d %s", name, c.mode, rec.Code, rec.Body)
			}
		}
	}
}

// Each run behind a card is looked up by its key.
func TestInboxTextLooksUpRunsByKey(t *testing.T) {
	db := setupTestDB(t)
	rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT title,body_md,payload_json FROM `+chataudience.InboxForReader(`SELECT * FROM inbox_items WHERE workspace_id='w' ORDER BY created_at DESC,id DESC LIMIT 100`), "u")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	// The view of what guests may use names its own tables like these rules do. A
	// guest gets the general sentence before any of them asks for it.
	view := map[int]bool{}
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		if view[id] = view[parent] || strings.HasSuffix(step, " live_access_grants"); view[id] {
			continue
		}
		// "item" is the page of items chosen from inbox_items.
		for _, table := range []string{"inbox_items", "first", "next", "root", "asked", "own", "a", "c", "o", "reader", "wm", "p", "issue", "m"} {
			if step == "SCAN "+table || strings.HasPrefix(step, "SCAN "+table+" ") {
				t.Errorf("reads a whole table: %s", step)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
