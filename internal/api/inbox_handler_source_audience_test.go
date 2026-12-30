package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// Who may read a question or approval. Every expectation below is written out
// from the product rule, never derived from the SQL under test.
type sourceAudience int

const (
	// No private source behind the row: the whole workspace reads it.
	everyone sourceAudience = iota
	// A live question or approval from the author's private chat: the author
	// and the trusted workspace operators.
	chatReaders
	// The private source is gone and the host marker is what remains.
	nobody
	// A question without a verified run: whoever can read its chat now.
	chatNow
	// Nothing says whose question it was: owners and admins.
	operators
)

type sourceAudienceReader struct {
	user, role string
	private    bool // reads the author's private chat
	operator   bool
}

var sourceAudienceReaders = []sourceAudienceReader{
	{"owner", "OWNER", true, true},
	{"admin", "ADMIN", true, true},
	{"author", "MEMBER", true, false},
	{"peer", "MEMBER", false, false},
	{"guest", "MEMBER", false, false},
}

type sourceAudienceRow struct {
	id       string
	audience sourceAudience
}

func visibleSourceIDs(rows []sourceAudienceRow, private, chat, operator bool) []string {
	out := []string{}
	for _, row := range rows {
		if row.audience == everyone || (row.audience == chatReaders && private) ||
			(row.audience == chatNow && chat) || (row.audience == operators && operator) {
			out = append(out, row.id)
		}
	}
	return out
}

// Newest first, the order every page must keep. Neighbouring rows share a
// timestamp, so the id tie-break is part of the expectation.
var sourceAudienceInbox = []sourceAudienceRow{
	{"i19-message", everyone},
	{"i18-live", chatReaders},
	{"i17-live-unmarked", chatReaders},
	{"i16-soft-deleted", nobody},
	{"i15-gone", nobody},
	{"i14-gone-twice", nobody},
	{"i13-gone-unmarked", everyone},
	{"i12-legacy", everyone},
	{"i11-agent-marker", everyone},
	{"i10-other-type-marker", everyone},
	{"i09-foreign-marker", everyone},
	{"i08-number", nobody},
	{"i07-null", everyone},
	{"i06-missing-key", everyone},
	{"i05-broken", everyone},
	// Another kind that happens to carry a retired question's id.
	{"i04-waitpoint", everyone},
}

var sourceAudienceJournal = []sourceAudienceRow{
	{"j30-live", chatReaders},
	{"j29-live-unmarked", chatReaders},
	{"j28-soft-deleted", nobody},
	{"j27-gone", nobody},
	{"j26-gone-twice", nobody},
	{"j25-gone-unmarked", operators},
	{"j24-legacy", chatNow},
	{"j23-agent-marker", operators},
	{"j22-other-type-marker", operators},
	{"j21-foreign-marker", operators},
	// Between two journal refs the JSON types must agree.
	{"j20-number", nobody},
	{"j19-number-as-text", operators},
	{"j18-approval-live", chatReaders},
	{"j17-approval-live-retired", nobody},
	{"j16-approval-gone", nobody},
	{"j15-approval-gone-twice", nobody},
	{"j14-approval-gone-unmarked", operators},
	{"j13-approval-legacy", operators},
	{"j12-approval-agent-marker", operators},
	{"j11-approval-foreign-marker", operators},
	{"j10-approval-number", nobody},
	{"j09-approval-number-as-text", operators},
	{"j08-no-refs", operators},
	{"j07-null-refs", operators},
	{"j06-broken-refs", operators},
}

func sourceAudienceFixture(t *testing.T) *sql.DB {
	t.Helper()
	db := setupTestDB(t)
	exec := func(query string, args ...any) { t.Helper(); execOrFatal(t, db, query, args...) }
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws'),('foreign','Foreign','foreign')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','Crew','crew')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent','ws','crew','Agent','agent')`)
	for _, m := range []struct{ user, workspace, role, mode string }{
		{"owner", "ws", "OWNER", "trusted"},
		{"admin", "ws", "ADMIN", "trusted"},
		{"author", "ws", "MEMBER", "trusted"},
		{"peer", "ws", "MEMBER", "trusted"},
		{"guest", "ws", "MEMBER", "restricted"},
		{"outsider", "foreign", "OWNER", "trusted"},
	} {
		exec(`INSERT INTO users(id,email) VALUES(?,?)`, m.user, m.user+"@example.test")
		exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES(?,?,?,?,?)`, m.user+"-member", m.workspace, m.user, m.role, m.mode)
	}
	// A chat grant opens the guest's own chats, not the author's questions.
	exec(`INSERT INTO access_grants(id,member_id,resource_kind,agent_id,operation,created_by,created_at) VALUES('guest-grant','guest-member','agent','agent','chat','owner','2026-10-02T00:00:00Z')`)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat','ws','agent','author','private')`)
	exec(`INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,actor_type,summary,trace_id,payload)
		SELECT 'proof','ws','agent','2026-10-01T00:00:00.000Z','run.started','system','Started','run',
		json_object('trigger_type','USER','chat_id',id,'trigger_message_id','message','human_authority',
		json_object('workspace_id','ws','chat_id',id,'agent_id','agent','chat_generation',authority_generation)) FROM chats WHERE id='chat'`)

	for _, e := range []struct{ id, run, deleted string }{
		{"live", "run", ""}, {"live-unmarked", "run", ""}, {"soft-deleted", "run", "2026-10-02T00:00:00Z"}, {"legacy", "", ""},
	} {
		exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,source_run_id,created_at,deleted_at)
			VALUES(?,'ws','crew','chat','agent','Question','TEXT',NULLIF(?,''),'2026-10-01T00:00:00Z',NULLIF(?,''))`, e.id, e.run, e.deleted)
	}
	const approval = `{"tool":"agent_run","gate_mode":"sync","correlation":{"trigger_type":"human_chat","chat_id":"chat","run_id":"run","trigger_message_id":"message"}}`
	for id, payload := range map[string]string{"ap-live": approval, "ap-live-retired": approval, "ap-legacy": `{}`} {
		exec(`INSERT INTO approvals_queue(id,workspace_id,crew_id,agent_id,requested_by,kind,reason,payload) VALUES(?,'ws','crew','agent','agent','custom','Approval',?)`, id, payload)
	}

	const question, retired = "escalation.source_classified", "approval.source_retired"
	for i, m := range []struct{ workspace, entryType, actor, refs string }{
		{"ws", question, "system", `{"escalation_id":"live"}`},
		{"ws", question, "system", `{"escalation_id":"soft-deleted"}`},
		{"ws", question, "system", `{"escalation_id":"gone"}`},
		{"ws", question, "system", `{"escalation_id":"gone-twice"}`},
		{"ws", question, "system", `{"escalation_id":"gone-twice"}`},
		{"ws", question, "system", `{"escalation_id":1001}`},
		{"ws", question, "system", `{"escalation_id":null}`},
		{"ws", question, "system", `{}`},
		{"ws", question, "system", `{"escalation_id":"broken"`},
		{"foreign", question, "system", `{"escalation_id":"foreign-marker"}`},
		{"ws", retired, "system", `{"escalation_id":"other-type-marker"}`},
		{"ws", retired, "system", `{"approval_id":"ap-live-retired"}`},
		{"ws", retired, "system", `{"approval_id":"ap-gone"}`},
		{"ws", retired, "system", `{"approval_id":"ap-gone-twice"}`},
		{"ws", retired, "system", `{"approval_id":"ap-gone-twice"}`},
		{"ws", retired, "system", `{"approval_id":77}`},
		{"ws", retired, "system", `{"approval_id":null}`},
		{"ws", retired, "system", `{"approval_id":"broken"`},
		{"foreign", retired, "system", `{"approval_id":"ap-foreign-marker"}`},
		// Not written by the host, so neither hides anything.
		{"ws", question, "agent", `{"escalation_id":"agent-marker"}`},
		{"ws", retired, "agent", `{"approval_id":"ap-agent-marker"}`},
	} {
		exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,refs) VALUES(?,?,'2026-10-01T00:00:00.000Z',?,?,'Marker',?)`,
			fmt.Sprintf("marker-%02d", i), m.workspace, m.entryType, m.actor, m.refs)
	}

	at := func(rank int) string { return fmt.Sprintf("2026-10-03T00:00:%02d.000Z", rank/2) }
	rank := func(id string) (n int) {
		t.Helper()
		if _, err := fmt.Sscanf(id[1:3], "%d", &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	inboxSource := map[string]string{"i19-message": "message", "i08-number": "1001", "i07-null": "null", "i06-missing-key": "", "i04-waitpoint": "gone"}
	inboxKind := map[string]string{"i19-message": "message", "i04-waitpoint": "waitpoint"}
	for _, row := range sourceAudienceInbox {
		source, ok := inboxSource[row.id]
		if !ok {
			source = row.id[4:]
		}
		kind := inboxKind[row.id]
		if kind == "" {
			kind = "escalation"
		}
		exec(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,created_at) VALUES(?,'ws',?,?,'needle',?)`, row.id, kind, source, at(rank(row.id)))
	}
	journalRefs := map[string]string{
		"j20-number": `{"escalation_id":1001}`, "j19-number-as-text": `{"escalation_id":"1001"}`,
		"j10-approval-number": `{"approval_id":77}`, "j09-approval-number-as-text": `{"approval_id":"77"}`,
		"j08-no-refs": `{}`, "j07-null-refs": `{"escalation_id":null,"approval_id":null}`, "j06-broken-refs": `{"escalation_id":"gone"`,
	}
	for _, row := range sourceAudienceJournal {
		refs, ok := journalRefs[row.id]
		if !ok {
			if name, isApproval := strings.CutPrefix(row.id[4:], "approval-"); isApproval {
				refs = fmt.Sprintf(`{"approval_id":"ap-%s"}`, name)
			} else {
				refs = fmt.Sprintf(`{"escalation_id":"%s"}`, name)
			}
		}
		exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,refs) VALUES(?,'ws',?,'peer.escalation','agent','needle',?)`, row.id, at(rank(row.id)), refs)
	}

	// The same source ids in a workspace without those markers stay readable.
	exec(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,created_at) VALUES
		('f2-gone','foreign','escalation','gone','needle','2026-10-03T00:00:02.000Z'),
		('f1-hidden','foreign','escalation','foreign-marker','needle','2026-10-03T00:00:01.000Z')`)
	exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,refs) VALUES
		('fj2-gone','foreign','2026-10-03T00:00:02.000Z','peer.escalation','agent','needle','{"escalation_id":"gone","approval_id":"ap-gone"}'),
		('fj1-hidden','foreign','2026-10-03T00:00:01.000Z','peer.escalation','agent','needle','{"escalation_id":"foreign-marker"}'),
		('fj0-hidden','foreign','2026-10-03T00:00:01.000Z','peer.escalation','agent','needle','{"approval_id":"ap-foreign-marker"}')`)
	return db
}

func sourceAudienceGet(t *testing.T, handler http.HandlerFunc, workspace, user, role string, params url.Values, out any) {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest("GET", "/?"+params.Encode(), nil), user, workspace, role)
	rr := httptest.NewRecorder()
	handler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s %v: %d %s", user, params, rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

// assertSourceAudience reads every surface as one user: whole list, each page,
// search, totals and the bell.
func assertSourceAudience(t *testing.T, db *sql.DB, workspace, user, role string, wantInbox, wantJournal []string) {
	t.Helper()
	inbox := NewInboxHandler(db, newTestLogger(), nil)
	type inboxPage struct {
		Rows []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"rows"`
		UnreadCount  int            `json:"unread_count"`
		NextCursor   string         `json:"next_cursor"`
		ActiveByKind map[string]int `json:"active_by_kind"`
	}
	for name, params := range map[string]url.Values{
		"list": {}, "pages": {"limit": {"3"}}, "unread": {"state": {"unread"}}, "search": {"q": {"needle"}},
	} {
		got := []string{}
		kinds := map[string]int{}
		for {
			var page inboxPage
			sourceAudienceGet(t, inbox.List, workspace, user, role, params, &page)
			for _, row := range page.Rows {
				got = append(got, row.ID)
				kinds[row.Kind]++
			}
			if page.UnreadCount != len(wantInbox) {
				t.Errorf("%s inbox %s badge = %d, want %d", user, name, page.UnreadCount, len(wantInbox))
			}
			active := 0
			for _, n := range page.ActiveByKind {
				active += n
			}
			if active != len(wantInbox) {
				t.Errorf("%s inbox %s active = %v, want %d", user, name, page.ActiveByKind, len(wantInbox))
			}
			if page.NextCursor == "" {
				break
			}
			params.Set("cursor", page.NextCursor)
		}
		if !slices.Equal(got, wantInbox) {
			t.Errorf("%s inbox %s\n got %v\nwant %v", user, name, got, wantInbox)
		}
	}
	var bell struct {
		UnreadCount int `json:"unread_count"`
	}
	sourceAudienceGet(t, inbox.UnreadCount, workspace, user, role, nil, &bell)
	var counts struct{ Total, Unread int }
	sourceAudienceGet(t, inbox.Counts, workspace, user, role, nil, &counts)
	if bell.UnreadCount != len(wantInbox) || counts.Total != len(wantInbox) || counts.Unread != len(wantInbox) {
		t.Errorf("%s bell=%d counts=%+v, want %d", user, bell.UnreadCount, counts, len(wantInbox))
	}

	entries := NewJournalHandler(db, newTestLogger(), nil)
	for name, params := range map[string]url.Values{
		"list":  {"entry_type": {"peer.escalation"}},
		"pages": {"entry_type": {"peer.escalation"}, "limit": {"4"}}, "search": {"q": {"needle"}},
	} {
		var count struct{ Total int }
		sourceAudienceGet(t, entries.Count, workspace, user, role, params, &count)
		if count.Total != len(wantJournal) {
			t.Errorf("%s journal %s count = %d, want %d", user, name, count.Total, len(wantJournal))
		}
		got := []string{}
		for {
			var page struct {
				Entries []struct {
					ID string `json:"id"`
				} `json:"entries"`
				NextCursor string `json:"next_cursor"`
			}
			sourceAudienceGet(t, entries.List, workspace, user, role, params, &page)
			for _, entry := range page.Entries {
				got = append(got, entry.ID)
			}
			if page.NextCursor == "" {
				break
			}
			params.Set("cursor", page.NextCursor)
		}
		if !slices.Equal(got, wantJournal) {
			t.Errorf("%s journal %s\n got %v\nwant %v", user, name, got, wantJournal)
		}
	}
	// Host markers are never listed; the two agent-written ones are ordinary.
	var markers struct{ Total int }
	sourceAudienceGet(t, entries.Count, workspace, user, role, url.Values{"entry_type": {"escalation.source_classified,approval.source_retired"}}, &markers)
	if want := map[string]int{"ws": 2}[workspace]; markers.Total != want {
		t.Errorf("%s sees %d marker entries, want %d", user, markers.Total, want)
	}
}

func TestSourceAudienceMatrix(t *testing.T) {
	db := sourceAudienceFixture(t)
	read := auditedReaderDB(t, db)
	authorLeft := false
	assertAll := func(t *testing.T, private func(sourceAudienceReader) bool) {
		t.Helper()
		for _, r := range sourceAudienceReaders {
			chat := r.private && (r.user != "author" || !authorLeft)
			assertSourceAudience(t, read, "ws", r.user, r.role,
				visibleSourceIDs(sourceAudienceInbox, private(r), chat, r.operator), visibleSourceIDs(sourceAudienceJournal, private(r), chat, r.operator))
		}
	}
	t.Run("current members", func(t *testing.T) {
		assertAll(t, func(r sourceAudienceReader) bool { return r.private })
	})
	t.Run("another workspace", func(t *testing.T) {
		assertSourceAudience(t, read, "foreign", "outsider", "OWNER", []string{"f2-gone"}, []string{"fj2-gone"})
		// A foreign owner gains nothing from the private chat even when a
		// caller selects this workspace for them.
		assertSourceAudience(t, read, "ws", "outsider", "OWNER",
			visibleSourceIDs(sourceAudienceInbox, false, false, false), visibleSourceIDs(sourceAudienceJournal, false, false, false))
	})
	t.Run("author removed from the workspace", func(t *testing.T) {
		execOrFatal(t, db, `DELETE FROM workspace_members WHERE id='author-member'`)
		authorLeft = true
		assertAll(t, func(r sourceAudienceReader) bool { return r.private && r.user != "author" })
	})
	t.Run("source agent deleted", func(t *testing.T) {
		execOrFatal(t, db, `UPDATE agents SET deleted_at='2026-10-04T00:00:00Z' WHERE id='agent'`)
		assertAll(t, func(sourceAudienceReader) bool { return false })
	})
}

// The bell counts what this caller has not read. Another person's receipt and
// the shared first-read state do not lower it; a resolved item never counts.
func TestInboxBadgeKeepsReceiptsAndResolved(t *testing.T) {
	db := sourceAudienceFixture(t)
	execOrFatal(t, db, `DELETE FROM inbox_items`)
	for _, item := range []struct {
		id, state, role string
		readers         []string
	}{
		{"untouched", "unread", "", nil},
		{"read-by-owner", "read", "", []string{"owner"}},
		{"read-by-both", "read", "", []string{"owner", "peer"}},
		{"read-state-without-receipt", "read", "", nil},
		{"receipt-on-unread", "unread", "", []string{"peer"}},
		{"resolved", "resolved", "", nil},
		{"resolved-read", "resolved", "", []string{"owner"}},
		{"operators-only", "unread", "ADMIN", nil},
	} {
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,state,target_role) VALUES(?,'ws','message',?,'t',?,NULLIF(?,''))`, item.id, item.id, item.state, item.role)
		for _, user := range item.readers {
			execOrFatal(t, db, `INSERT INTO inbox_item_reads(inbox_item_id,user_id) VALUES(?,?)`, item.id, user)
		}
	}
	h := NewInboxHandler(db, newTestLogger(), nil)
	for _, tc := range []struct {
		user, role string
		want       []string
	}{
		{"owner", "OWNER", []string{"operators-only", "read-state-without-receipt", "receipt-on-unread", "untouched"}},
		{"peer", "MEMBER", []string{"read-by-owner", "read-state-without-receipt", "untouched"}},
		{"author", "MEMBER", []string{"read-by-both", "read-by-owner", "read-state-without-receipt", "receipt-on-unread", "untouched"}},
	} {
		var list struct {
			Rows []struct {
				ID string `json:"id"`
			} `json:"rows"`
			UnreadCount int `json:"unread_count"`
		}
		sourceAudienceGet(t, h.List, "ws", tc.user, tc.role, url.Values{"state": {"unread"}}, &list)
		got := []string{}
		for _, row := range list.Rows {
			got = append(got, row.ID)
		}
		slices.Sort(got)
		var bell struct {
			UnreadCount int `json:"unread_count"`
		}
		sourceAudienceGet(t, h.UnreadCount, "ws", tc.user, tc.role, nil, &bell)
		if !slices.Equal(got, tc.want) || list.UnreadCount != len(tc.want) || bell.UnreadCount != len(tc.want) {
			t.Errorf("%s unread=%v list badge=%d bell=%d, want %v", tc.user, got, list.UnreadCount, bell.UnreadCount, tc.want)
		}
	}
}

// The marker lookups run once per inbox item and per journal entry, so each
// must be an exact probe; by type alone it rereads every marker each time.
func TestSourceAudienceMarkerLookupsAreIndexed(t *testing.T) {
	db := sourceAudienceFixture(t)
	plan := func(query string, args []any) string {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var detail string
			if err := rows.Scan(new(int), new(int), new(int), &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, " marker ") || strings.Contains(detail, " retired ") || strings.Contains(detail, " inbox_items") {
				lines = append(lines, detail)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	visibility, visibilityArgs := inboxVisibilityClause("peer", "MEMBER")
	check := func(t *testing.T) {
		badge := plan(inboxUnreadCountSQL(visibility), append([]any{"peer", "ws"}, visibilityArgs...))
		entries := plan(`SELECT id FROM journal_entries WHERE workspace_id=? AND `+chataudience.DecisionJournalReadSQL+` ORDER BY ts DESC, id DESC LIMIT 100`,
			append([]any{"ws"}, chataudience.DecisionJournalReadArgs("peer")...))
		for _, want := range []struct{ plan, detail string }{
			{badge, "SEARCH marker USING INDEX idx_journal_question_marker_text (workspace_id=? AND <expr>=?)"},
			{badge, "SEARCH inbox_items USING INDEX idx_inbox_items_workspace_state_created (workspace_id=? AND state=?)"},
			{entries, "SEARCH marker USING INDEX idx_journal_question_marker (workspace_id=? AND <expr>=?)"},
			{entries, "SEARCH retired USING INDEX idx_journal_approval_marker (workspace_id=? AND <expr>=?)"},
		} {
			if !strings.Contains(want.plan, want.detail) {
				t.Errorf("plan lacks %q:\n%s", want.detail, want.plan)
			}
		}
	}
	const bulkMarkers = `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<2000)
		INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,refs)
		SELECT 'bulk-'||n,'ws',CASE n%4 WHEN 0 THEN 'escalation.source_classified' WHEN 1 THEN 'approval.source_retired' ELSE 'exec.command' END,
		'system','Bulk',json_object(CASE n%4 WHEN 0 THEN 'escalation_id' ELSE 'approval_id' END,'bulk-'||n) FROM c`
	execOrFatal(t, db, bulkMarkers)
	execOrFatal(t, db, `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<1000)
		INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,state)
		SELECT 'bulk-'||n,'ws','escalation','bulk-'||n,'Bulk',CASE WHEN n%20=0 THEN 'unread' ELSE 'resolved' END FROM c`)
	// The fixture was analyzed once, right after migration, when these tables
	// were empty: an installation that has grown since without a restart.
	t.Run("statistics from the empty installation", check)
	execOrFatal(t, db, `DELETE FROM sqlite_stat1`)
	execOrFatal(t, db, `ANALYZE sqlite_schema`) // reloads the planner's copy
	t.Run("no statistics", check)
	execOrFatal(t, db, `ANALYZE`)
	t.Run("current statistics", check)
	execOrFatal(t, db, `DELETE FROM journal_entries WHERE entry_type IN ('escalation.source_classified','approval.source_retired')`)
	execOrFatal(t, db, `ANALYZE`)
	execOrFatal(t, db, strings.Replace(bulkMarkers, "'bulk-'||n,'ws'", "'later-'||n,'ws'", 1))
	t.Run("statistics older than the first marker", check)
}
