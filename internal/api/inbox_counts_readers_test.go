package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// inboxReaders seeds one inbox for every kind of reader: a card whose text comes
// from a private chat, one from a run of the workspace, a reply in a chat, cards
// for a role or a person, and the plain items of the filter tests.
func inboxReaders(t *testing.T) (*InboxHandler, *runAudienceRig, map[string]string) {
	t.Helper()
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	db, ws := rig.h.db, rig.workspace
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('ra-guest','ra-guest@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m-guest',?,'ra-guest','MEMBER','restricted')`, ws)
	h := NewInboxHandler(db, newTestLogger(), nil)
	in := func(d time.Duration) string { return inboxQueryNow.Add(d).Format(time.RFC3339) }
	for _, s := range []inboxQuerySeed{
		{id: "p1", kind: "waitpoint", state: "unread", title: "Approve deploy", age: 1 * time.Minute, payload: `{"agent_name":"Riley","crew_id":"crew-1","timeout_at":"` + in(30*time.Minute) + `"}`},
		{id: "p2", kind: "waitpoint", state: "unread", title: "Approve spend", age: 2 * time.Minute, payload: `{"timeout_at":"` + in(5*time.Hour) + `"}`},
		{id: "p3", kind: "escalation", state: "read", title: "Need a token", senderType: "agent", senderName: "casey", age: 3 * time.Minute, payload: `{"escalation_type":"TEXT"}`},
		{id: "p4", kind: "failed_run", state: "unread", title: "Run failed", age: 4 * time.Minute},
		{id: "p5", kind: "message", state: "unread", title: "Hello", age: 5 * time.Minute},
		{id: "p6", kind: "failed_run", state: "resolved", title: "Old failure", age: 6 * time.Minute},
		{id: "p7", kind: "message", state: "unread", title: "Not JSON", payload: `{`, age: 7 * time.Minute},
	} {
		insertInboxQuerySeed(t, h, ws, s)
	}
	card := func(id, kind, source, user, role, payload string) {
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,target_role,title,body_md,sender_type,sender_name,state,blocking,payload_json,created_at)
 VALUES(?,?,?,?,NULLIF(?,''),NULLIF(?,''),'MARK title','MARK body','pipeline','MARK name','unread',1,?,'2026-10-19T08:00:00Z')`, id, ws, kind, source, user, role, payload)
	}
	card("private", "run_needs_human", rig.run, "", "", fmt.Sprintf(`{"context":{"run":%q}}`, rig.run))
	card("shared", "run_needs_human", "ra-manual", "", "", `{"context":{"run":"ra-manual"}}`)
	card("for managers", "message", "m1", "", "MANAGER", `{}`)
	card("for owners", "message", "m2", "", "OWNER", `{}`)
	card("for the member", "message", "m3", "ra-member", "", `{}`)
	card("reply", "message", "chat_reply_"+rig.chat+"_ra-participant", "ra-participant", "", fmt.Sprintf(`{"chat_id":%q}`, rig.chat))
	execOrFatal(t, db, `INSERT INTO inbox_item_reads(inbox_item_id,user_id) VALUES('p4','ra-owner'),('p4','ra-viewer'),('p5','ra-guest')`)
	return h, rig, map[string]string{rig.user: "MEMBER", "ra-participant": "MEMBER", "ra-owner": "OWNER", "ra-admin": "ADMIN",
		"ra-manager": "MANAGER", "ra-member": "MEMBER", "ra-viewer": "VIEWER", "ra-guest": "MEMBER"}
}

type inboxReaderRow struct {
	ID, Kind, State string
}

func readInboxAs(t *testing.T, f http.HandlerFunc, user, ws, role, query string, out any) {
	t.Helper()
	w := httptest.NewRecorder()
	f(w, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/inbox?"+query, nil), user, ws, role))
	if w.Code != http.StatusOK {
		t.Fatalf("%s, %s: %d %s", user, query, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

func listInboxAs(t *testing.T, h *InboxHandler, user, ws, role, query string, page int) []inboxReaderRow {
	t.Helper()
	var all []inboxReaderRow
	for cursor := ""; ; {
		var got struct {
			Rows []inboxReaderRow `json:"rows"`
			Next string           `json:"next_cursor"`
		}
		readInboxAs(t, h.List, user, ws, role, fmt.Sprintf("%s&limit=%d&cursor=%s", query, page, url.QueryEscape(cursor)), &got)
		all = append(all, got.Rows...)
		if cursor = got.Next; cursor == "" {
			return all
		}
	}
}

// The counts and the list are two statements over one set of rules, so for each
// reader and each filter the numbers are those of the rows the list returns.
func TestInboxCountsAreTheRowsOfTheListForEveryReader(t *testing.T) {
	_, rig, roles := inboxReaders(t)
	h := NewInboxHandler(readerDB(t, rig.h.db), newTestLogger(), nil)
	base := "now=" + url.QueryEscape(inboxQueryNow.Format(time.RFC3339))
	filters := []string{"", "&q=mark", "&unread=true", "&space=action", "&space=updates", "&space=history", "&kind=message", "&crew=crew-1", "&agent=casey", "&attention=decision&deadline=hour"}
	check := func(t *testing.T, user, role, filter string) {
		rows := listInboxAs(t, h, user, rig.workspace, role, base+filter, 500)
		var counts inboxCountsResponse
		readInboxAs(t, h.Counts, user, rig.workspace, role, base+filter, &counts)
		unread, kinds := 0, map[string]int{}
		for _, r := range rows {
			if r.State == "unread" {
				unread++
			}
			kinds[r.Kind]++
		}
		counted := map[string]int{}
		for kind, n := range counts.ByKind {
			counted[kind] = n.Action + n.Updates + n.History
		}
		if counts.Total != len(rows) || counts.Unread != unread || !reflect.DeepEqual(counted, kinds) {
			t.Errorf("%s %q: counts %d, %d unread, %v; the list has %d, %d unread, %v", user, filter, counts.Total, counts.Unread, counted, len(rows), unread, kinds)
		}
		if filter != "" && filter != "&q=mark" {
			return
		}
		for name, facet := range map[string]map[string]int{"attention": counts.ByAttention, "deadline": counts.ByDeadline} {
			for key, n := range facet {
				if listed := listInboxAs(t, h, user, rig.workspace, role, base+filter+"&"+name+"="+key, 500); len(listed) != n {
					t.Errorf("%s %q: %s %s counts %d, the list has %d", user, filter, name, key, n, len(listed))
				}
			}
		}
	}
	t.Run("readers", func(t *testing.T) {
		for user, role := range roles {
			t.Run(user, func(t *testing.T) {
				t.Parallel()
				for _, filter := range filters {
					check(t, user, role, filter)
				}
				if paged, whole := listInboxAs(t, h, user, rig.workspace, role, base, 4), listInboxAs(t, h, user, rig.workspace, role, base, 500); !reflect.DeepEqual(paged, whole) {
					t.Errorf("%s: pages of 4 give %v, one page %v", user, paged, whole)
				}
			})
		}
	})

	// How many items there are for each reader, and in how many the word of
	// the text can be found. A role that may open a private run finds its card by
	// the sender, which it is shown, and not by the text.
	want := map[string][2]int{rig.user: {9, 2}, "ra-participant": {10, 3}, "ra-owner": {11, 4}, "ra-admin": {10, 3}, "ra-manager": {10, 3}, "ra-member": {10, 2}, "ra-viewer": {9, 1}, "ra-guest": {9, 0}}
	expect := func(when string) {
		t.Helper()
		t.Run(when, func(t *testing.T) {
			for user, role := range roles {
				t.Run(user, func(t *testing.T) {
					t.Parallel()
					var all, found inboxCountsResponse
					readInboxAs(t, h.Counts, user, rig.workspace, role, base, &all)
					readInboxAs(t, h.Counts, user, rig.workspace, role, base+"&q=mark", &found)
					if got := [2]int{all.Total, found.Total}; got != want[user] {
						t.Errorf("%s, %s: %v items and items with the word, want %v", when, user, got, want[user])
					}
				})
			}
		})
	}
	expect("before")
	execOrFatal(t, rig.h.db, `DELETE FROM chat_participants WHERE chat_id=? AND user_id='ra-participant'`, rig.chat)
	want["ra-participant"] = [2]int{9, 1}
	expect("after the participant left the chat")
	t.Run("list after the participant left the chat", func(t *testing.T) {
		for _, filter := range []string{"", "&q=mark"} {
			t.Run("filter "+filter, func(t *testing.T) {
				t.Parallel()
				check(t, "ra-participant", "MEMBER", filter)
			})
		}
	})
}

type inboxStatementRecorder struct {
	driver.Connector
	mu         sync.Mutex
	statements map[string][]any
}

type inboxRecordedConn struct {
	driver.Conn
	r *inboxStatementRecorder
}

func (r *inboxStatementRecorder) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := r.Connector.Connect(ctx)
	return &inboxRecordedConn{c, r}, err
}

func (c *inboxRecordedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	values := make([]any, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	c.r.mu.Lock()
	c.r.statements[q] = values
	c.r.mu.Unlock()
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

// SQLite prepares a statement each time it is asked, and the rules for readers
// are long. A statement that repeats them for every column it sums took seconds
// to prepare with a handful of items, so its size is checked and not the time.
func TestInboxStatementsRepeatNoReaderRules(t *testing.T) {
	h, rig, _ := inboxReaders(t)
	var seq int
	var name, file string
	if err := h.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil || file == "" {
		t.Fatalf("no database file: %v", err)
	}
	base, err := sqlite.NewConnector("file:" + file)
	if err != nil {
		t.Fatal(err)
	}
	rec := &inboxStatementRecorder{Connector: base, statements: map[string][]any{}}
	db := sql.OpenDB(rec)
	defer db.Close()
	recorded := NewInboxHandler(db, newTestLogger(), nil)
	for _, query := range []string{"", "q=mark", "attention=decision&deadline=soon", "unread=true&space=action", "crew=crew-1&agent=casey"} {
		var ignored map[string]any
		readInboxAs(t, recorded.List, "ra-owner", rig.workspace, "OWNER", query, &ignored)
		readInboxAs(t, recorded.Counts, "ra-owner", rig.workspace, "OWNER", query, &ignored)
	}
	const most = 400000
	checked := 0
	for q, args := range rec.statements {
		if !strings.Contains(q, "inbox_items") {
			continue
		}
		checked++
		rows, err := h.db.Query("EXPLAIN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		t.Logf("%d instructions: %.60s", n, strings.Join(strings.Fields(q), " "))
		if n > most {
			t.Errorf("%d instructions, at most %d: %.300s", n, most, strings.Join(strings.Fields(q), " "))
		}
	}
	if checked < 10 {
		t.Fatalf("only %d statements were checked", checked)
	}
}
