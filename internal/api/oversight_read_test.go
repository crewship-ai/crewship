package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/ws"
)

const overseenMark = "OVERSEEN7731"

// newOverseenChat adds the reply of the author's private chat to the journal,
// and somebody who manages another workspace.
func newOverseenChat(t *testing.T) *rbacMatrix {
	m := newRunReaders(t)
	mustExec(t, m.f.db, `INSERT INTO workspaces(id,name,slug) VALUES('elsewhere','Elsewhere','elsewhere')`)
	seedInstanceUser(t, m.f.db, "outsider", "outsider@ex.com", "elsewhere", "MANAGER")
	m.tokens["outsider"] = mintTokenFor(t, m.f.db, "outsider", "overseenoutsider0000000000000")
	mustExec(t, m.f.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs) VALUES
		('overseen-reply',?,'fcrew','sweep-agent',?,'chat.agent_response','info','agent','`+overseenMark+`','{}','{"chat_id":"sweep-chat"}')`,
		rbacWS, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	return m
}

// oversight lists what is on record for a person, as "entity metadata".
func (m *rbacMatrix) oversight(user string) []string {
	m.f.t.Helper()
	rows, err := m.f.db.Query(`SELECT entity_type||':'||entity_id||' '||metadata FROM audit_logs WHERE user_id=? AND workspace_id=? AND action=?`, rbacUserID(user), rbacWS, chataudience.OversightAction)
	if err != nil {
		m.f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			m.f.t.Fatal(err)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func overseenRecord(role, surface string) string {
	return `chat:sweep-chat {"result":"allowed","role":"` + role + `","surface":"` + surface + `"}`
}

// The journal and the chat list of another person's private chat: owners,
// admins and managers of the workspace read it and are on record, nobody else
// reads it, and the author is not recorded.
func TestOversightReadsAreRecorded(t *testing.T) {
	m := newOverseenChat(t)
	for user, role := range map[string]string{"wsowner": "OWNER", "wsadmin": "ADMIN", "manager": "MANAGER", "author": "", "member": "-", "viewer": "-", "guest": "-", "guestadmin": "-", "outsider": "-"} {
		want := []string{}
		for _, read := range []struct{ surface, path, mark string }{
			{"journal_list", "/api/v1/journal?limit=200", overseenMark},
			{"journal_search", "/api/v1/journal?q=" + overseenMark, overseenMark},
			{"journal_entry", "/api/v1/journal/overseen-reply", overseenMark},
			{"chat_list", "/api/v1/agents/sweep-agent/chats", `"sweep-chat"`},
			{"chat_search", "/api/v1/agents/sweep-agent/chats?q=private", `"sweep-chat"`},
		} {
			// The second read right after it adds nothing.
			for range 2 {
				rr := m.do(user, "GET", read.path, "")
				if got := strings.Contains(rr.Body.String(), read.mark); got != (role != "-") {
					t.Errorf("%s GET %s: %d, reads %v", user, read.path, rr.Code, got)
				}
			}
			if role != "" && role != "-" {
				want = append(want, overseenRecord(role, read.surface))
			}
		}
		sort.Strings(want)
		if got := m.oversight(user); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s on record:\n%s\nwant:\n%s", user, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	// The record stands for one hour in a list and one minute for an entry.
	mustExec(t, m.f.db, `UPDATE audit_logs SET created_at=? WHERE user_id='manager'`, time.Now().UTC().Add(-2*time.Minute).Format("2006-01-02T15:04:05.000000000Z"))
	before := len(m.oversight("manager"))
	m.do("manager", "GET", "/api/v1/journal?limit=200", "")
	if n := len(m.oversight("manager")); n != before {
		t.Errorf("a list repeated within the hour is recorded again: %d, was %d", n, before)
	}
	m.do("manager", "GET", "/api/v1/journal/overseen-reply", "")
	if n := len(m.oversight("manager")); n != before+1 {
		t.Errorf("an entry opened later is not recorded: %d, was %d", n, before)
	}
}

// The first read of a chat is recorded however recently another one was, and a
// search records every chat whose text it returned and no other.
func TestOversightRecordsEachChatOnce(t *testing.T) {
	m := newOverseenChat(t)
	for _, chat := range []string{"overseen-second", "overseen-third"} {
		mustExec(t, m.f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin) VALUES(?,'sweep-agent',?,'author','Other','private','UI')`, chat, rbacWS)
		word := overseenMark
		if chat == "overseen-third" {
			word = "unrelated"
		}
		mustExec(t, m.f.db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'chat.agent_response','agent',?,'{}',json_object('chat_id',?))`,
			"reply-"+chat, rbacWS, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), word, chat)
	}
	record := func(chat, surface string) string {
		return strings.Replace(overseenRecord("MANAGER", surface), "sweep-chat", chat, 1)
	}
	want := []string{record("sweep-chat", "journal_search"), record("overseen-second", "journal_search")}
	check := func(when string) {
		t.Helper()
		sort.Strings(want)
		if got := m.oversight("manager"); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s on record:\n%s\nwant:\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	m.do("manager", "GET", "/api/v1/journal?q="+overseenMark, "")
	check("after the search")
	for _, chat := range []string{"overseen-second", "overseen-third"} {
		m.do("manager", "GET", "/api/v1/journal/reply-"+chat, "")
		want = append(want, record(chat, "journal_entry"))
	}
	check("after opening two chats")
}

// Without the record nothing is handed out, whether the write fails or is
// silently dropped. The author does not depend on it.
func TestOversightWithoutARecordReadsNothing(t *testing.T) {
	for name, body := range map[string]string{"failed": `RAISE(ABORT,'audit unavailable')`, "dropped": `RAISE(IGNORE)`} {
		t.Run(name, func(t *testing.T) {
			m := newOverseenChat(t)
			mustExec(t, m.f.db, `CREATE TRIGGER no_oversight BEFORE INSERT ON audit_logs WHEN NEW.action='`+chataudience.OversightAction+`' BEGIN SELECT `+body+`; END`)
			for _, path := range []string{"/api/v1/journal?limit=200", "/api/v1/journal?q=" + overseenMark, "/api/v1/journal/overseen-reply", "/api/v1/agents/sweep-agent/chats"} {
				for _, user := range []string{"wsowner", "wsadmin", "manager"} {
					if rr := m.do(user, "GET", path, ""); rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), overseenMark) || strings.Contains(rr.Body.String(), "sweep-chat") {
						t.Errorf("%s GET %s without a record: %d %s", user, path, rr.Code, rr.Body)
					}
				}
				if rr := m.do("author", "GET", path, ""); rr.Code != http.StatusOK {
					t.Errorf("author GET %s: %d %s", path, rr.Code, rr.Body)
				}
			}
			for _, user := range []string{"wsowner", "manager"} {
				if rr := m.do(user, "POST", "/api/v1/automations/preview", overseenPreview); rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "matched") {
					t.Errorf("%s previews without a record: %d %s", user, rr.Code, rr.Body)
				}
			}
			if ok, err := chataudience.ReadConversation(t.Context(), m.f.db, "sweep-chat", "manager", rbacWS, chataudience.SurfaceMessages, false); ok || err == nil {
				t.Errorf("conversation without a record: %v %v", ok, err)
			}
		})
	}
}

// Reading is all a manager gets.
func TestOversightIsReadOnly(t *testing.T) {
	m := newOverseenChat(t)
	for _, call := range []struct{ method, path, body string }{
		{"PATCH", "/api/v1/agents/sweep-agent/chats/sweep-chat", `{"title":"Taken"}`},
		{"DELETE", "/api/v1/agents/sweep-agent/chats/sweep-chat", ""},
		{"POST", "/api/v1/chats/sweep-chat/participants", `{"user_id":"manager"}`},
		{"POST", "/api/v1/chats/sweep-chat/steer", `{"content":"stop"}`},
		{"GET", "/api/v1/chats/sweep-chat/attachments", ""},
	} {
		if rr := m.do("manager", call.method, call.path, call.body); rr.Code < 400 || rr.Code >= 500 {
			t.Errorf("manager %s %s: %d %s", call.method, call.path, rr.Code, rr.Body)
		}
	}
	// The page is told, so that it does not offer to write.
	for user, want := range map[string]string{"author": "true", "wsadmin": "true", "manager": "false"} {
		if rr := m.do(user, "GET", "/api/v1/agents/sweep-agent/chats", ""); !strings.Contains(rr.Body.String(), `"caller_can_write":`+want) {
			t.Errorf("%s is not told caller_can_write=%s: %s", user, want, rr.Body)
		}
	}
	// What the manager has seen is their own mark, not a change of the chat.
	if rr := m.do("manager", "PUT", "/api/v1/agents/sweep-agent/chats/sweep-chat/read", ""); rr.Code != http.StatusOK {
		t.Errorf("manager marks the chat as seen: %d %s", rr.Code, rr.Body)
	}
	if rr := m.do("member", "PUT", "/api/v1/agents/sweep-agent/chats/sweep-chat/read", ""); rr.Code != http.StatusNotFound {
		t.Errorf("member marks the chat as seen: %d %s", rr.Code, rr.Body)
	}
	var title string
	if err := m.f.db.QueryRow(`SELECT title FROM chats WHERE id='sweep-chat'`).Scan(&title); err != nil || title != "Private" {
		t.Errorf("chat is now %q %v", title, err)
	}
	gate := ws.NewDBChannelAuthorizer(m.f.db)
	for user, want := range map[string][2]bool{"author": {true, true}, "boss": {true, true}, "manager": {true, false}, "member": {false, false}, "viewer": {false, false}, "guest": {false, false}, "outsider": {false, false}} {
		watch, err := gate.CanSubscribe(t.Context(), user, "session:sweep-chat")
		if err != nil {
			t.Fatal(err)
		}
		act, err := gate.CanAct(t.Context(), user, "sweep-chat")
		if err != nil {
			t.Fatal(err)
		}
		if watch != want[0] || act != want[1] {
			t.Errorf("%s watches %v and writes %v, want %v", user, watch, act, want)
		}
	}
	if got := m.oversight("manager"); len(got) != 2 || got[0] != overseenRecord("MANAGER", "chat_list") || got[1] != overseenRecord("MANAGER", "live") {
		t.Errorf("watching is on record as %v", got)
	}
}

// Who reads an entry about a credential, and a chat with private artifact work,
// stays as it was.
func TestOversightLeavesOtherRecordsAlone(t *testing.T) {
	m := newOverseenChat(t)
	mustExec(t, m.f.db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES('overseen-keeper',?,?,'keeper.request','agent','request','{"intent":"why"}','{"chat_id":"sweep-chat"}')`,
		rbacWS, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	for user, want := range map[string]int{"wsadmin": 200, "author": 200, "manager": 200, "member": 404} {
		if rr := m.do(user, "GET", "/api/v1/journal/overseen-keeper", ""); rr.Code != want {
			t.Errorf("%s reads the Keeper entry: %d, want %d", user, rr.Code, want)
		}
	}
	mustExec(t, m.f.db, `UPDATE chats SET private_artifact_author_user_id='author' WHERE id='sweep-chat'`)
	for user, want := range map[string]bool{"wsowner": true, "wsadmin": false, "manager": false} {
		if got := m.do(user, "GET", "/api/v1/journal/overseen-reply", "").Code == http.StatusOK; got != want {
			t.Errorf("%s reads a sealed chat: %v, want %v", user, got, want)
		}
	}
	if ok, err := chataudience.ReadConversation(t.Context(), m.f.db, "sweep-chat", "manager", rbacWS, chataudience.SurfaceMessages, false); ok || err != nil {
		t.Errorf("manager opens a sealed chat: %v %v", ok, err)
	}
	if got, want := strings.Join(m.oversight("manager"), "\n"), overseenRecord("MANAGER", "journal_entry")+"\n"+strings.Replace(overseenRecord("MANAGER", "messages"), "allowed", "denied", 1); got != want {
		t.Errorf("the refusal is on record as %q, want %q", got, want)
	}
}

// A chat no person opened is not somebody's private chat, unless it is a step of
// a routine that was started from one.
func TestOversightOfMachineChats(t *testing.T) {
	m := newOverseenChat(t)
	mustExec(t, m.f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin,pipeline_step_id) VALUES
		('overseen-cron','sweep-agent',?,NULL,'Nightly','private','CRON',NULL),('overseen-step','sweep-agent',?,NULL,'Step','private','ROUTINE','step')`, rbacWS, rbacWS)
	for _, chat := range []string{"overseen-cron", "overseen-step"} {
		if ok, err := chataudience.ReadConversation(t.Context(), m.f.db, chat, "manager", rbacWS, chataudience.SurfaceMessages, false); err != nil || !ok {
			t.Errorf("%s: %v %v", chat, ok, err)
		}
	}
	m.do("manager", "GET", "/api/v1/agents/sweep-agent/chats", "")
	got := strings.Join(m.oversight("manager"), "\n")
	if strings.Contains(got, "overseen-cron") || strings.Count(got, "chat:overseen-step ") != 2 {
		t.Errorf("on record:\n%s", got)
	}
}

// The transcript itself, in both forms the route has.
func TestOversightOfTheTranscript(t *testing.T) {
	m := newOverseenChat(t)
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	demote := false
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if demote {
			mustExec(t, m.f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='manager'`)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messages":[{"id":"m1","role":"user","content":"` + overseenMark + `","timestamp":"2026-12-01T00:00:00Z"}]}`))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	h := NewProxyHandler(m.f.db, newTestLogger(), socket)
	read := func(user, role, query string) *httptest.ResponseRecorder {
		req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/chats/sweep-chat/messages"+query, nil), user, rbacWS, role)
		req.SetPathValue("chatId", "sweep-chat")
		rr := httptest.NewRecorder()
		h.ChatMessages(rr, req)
		return rr
	}
	for user, want := range map[string]int{"boss": 200, "author": 200, "manager": 200, "member": 404, "viewer": 404, "outsider": 404} {
		if rr := read(user, "VIEWER", ""); rr.Code != want || strings.Contains(rr.Body.String(), overseenMark) != (want == 200) {
			t.Errorf("%s: %d %s, want %d", user, rr.Code, rr.Body, want)
		}
	}
	if got := m.oversight("manager"); len(got) != 1 || got[0] != overseenRecord("MANAGER", "messages") {
		t.Errorf("on record: %v", got)
	}
	// The role is taken away while the text is being fetched.
	demote = true
	for _, query := range []string{"", "?projection=source_v1"} {
		mustExec(t, m.f.db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id='manager'`)
		if rr := read("manager", "MANAGER", query); strings.Contains(rr.Body.String(), overseenMark) || rr.Code < 400 {
			t.Errorf("%q after losing the role: %d %s", query, rr.Code, rr.Body)
		}
	}
}

// A transcript that could not be fetched was not read, and a record of it would
// hide the real read.
func TestOversightOfATranscriptThatDidNotArrive(t *testing.T) {
	m := newOverseenChat(t)
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	answer := ""
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch answer {
		case "refused":
			http.Error(w, `{"error":"history unavailable"}`, http.StatusInternalServerError)
			return
		case "long":
			_, _ = io.WriteString(w, `{"messages":[`)
			for i := 1; i <= 5; i++ {
				_, _ = fmt.Fprintf(w, `{"id":"m%d","content":"%s"}%s`, i, strings.Repeat("x", 16<<20), strings.Repeat(",", min(1, 5-i)))
			}
			_, _ = io.WriteString(w, `]}`)
			return
		case "broken off":
			w.Header().Set("Content-Length", "100000")
		}
		_, _ = w.Write([]byte(`{"messages":[{"id":"m1","role":"user","content":"` + overseenMark + `","timestamp":"2026-12-01T00:00:00Z"}]}`))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	h := NewProxyHandler(m.f.db, newTestLogger(), filepath.Join(dir, "s"))
	for _, role := range []string{"MANAGER", "ADMIN"} { // without and with costs
		for _, answer = range []string{"refused", "broken off", "whole"} {
			mustExec(t, m.f.db, `DELETE FROM audit_logs`)
			req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/chats/sweep-chat/messages", nil), "manager", rbacWS, role)
			req.SetPathValue("chatId", "sweep-chat")
			rr := httptest.NewRecorder()
			h.ChatMessages(rr, req)
			whole := answer == "whole"
			if (rr.Code == http.StatusOK) != whole || strings.Contains(rr.Body.String(), overseenMark) != whole || (len(m.oversight("manager")) == 1) != whole {
				t.Errorf("%s, %s: %d %s, on record %v", role, answer, rr.Code, rr.Body, m.oversight("manager"))
			}
		}
	}
	// A long conversation comes whole, every message once and in order, however
	// little of it is held in memory.
	answer = "long"
	mustExec(t, m.f.db, `DELETE FROM audit_logs`)
	req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/chats/sweep-chat/messages", nil), "manager", rbacWS, "ADMIN")
	req.SetPathValue("chatId", "sweep-chat")
	rr := httptest.NewRecorder()
	h.ChatMessages(rr, req)
	var got struct {
		Messages []struct{ ID, Content string }
	}
	err = json.Unmarshal(rr.Body.Bytes(), &got)
	var ids []string
	for _, message := range got.Messages {
		if len(message.Content) == 16<<20 {
			ids = append(ids, message.ID)
		}
	}
	if err != nil || rr.Code != http.StatusOK || strings.Join(ids, " ") != "m1 m2 m3 m4 m5" || len(m.oversight("manager")) != 1 {
		t.Errorf("a long conversation: %d, %d bytes, %v, messages %v, on record %v", rr.Code, rr.Body.Len(), err, ids, m.oversight("manager"))
	}
	mustExec(t, m.f.db, `DELETE FROM audit_logs`)
	if rr := m.do("manager", "GET", "/api/v1/chats/sweep-chat/runs/none/audit", ""); rr.Code != http.StatusNotFound || len(m.oversight("manager")) != 0 {
		t.Errorf("record of a run that is not there: %d, on record %v", rr.Code, m.oversight("manager"))
	}
}

// Both live channels stop with the role.
func TestOversightEndsWithTheRole(t *testing.T) {
	m := newOverseenChat(t)
	gate := ws.NewDBChannelAuthorizer(m.f.db)
	if ok, err := gate.CanDeliver(t.Context(), "manager", "session:sweep-chat"); err != nil || !ok {
		t.Fatalf("manager cannot watch: %v %v", ok, err)
	}
	notifier := &authorityStreamEmitter{emitRecorder: &emitRecorder{}, notify: make(chan struct{})}
	h := NewJournalHandler(m.f.db, newTestLogger(), notifier)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rec, first := httptest.NewRecorder(), true
	h.Stream(&authorityStreamWriter{ResponseRecorder: rec, afterFlush: func() {
		if !first {
			cancel()
			return
		}
		first = false
		mustExec(t, m.f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='manager'`)
		mustExec(t, m.f.db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES('overseen-later',?,?,'chat.agent_response','agent','later','{}','{"chat_id":"sweep-chat"}')`,
			rbacWS, time.Now().UTC().Add(time.Second).Format("2006-01-02T15:04:05.000Z"))
		seedJournalRow(t, h, "overseen-open", rbacWS, string(journal.EntryRunStarted), "info", "run", time.Now().UTC().Add(2*time.Second))
		close(notifier.notify)
	}}, withWorkspaceUser(httptest.NewRequestWithContext(ctx, "GET", "/api/v1/journal/stream", nil), "manager", rbacWS, "MANAGER"))
	body := rec.Body.String()
	if !strings.Contains(body, "overseen-reply") || !strings.Contains(body, "overseen-open") || strings.Contains(body, "overseen-later") {
		t.Errorf("stream around the change of role: %s", body)
	}
	if ok, err := gate.CanDeliver(t.Context(), "manager", "session:sweep-chat"); err != nil || ok {
		t.Errorf("still watching after losing the role: %v %v", ok, err)
	}
	if got := m.oversight("manager"); len(got) != 2 || got[0] != overseenRecord("MANAGER", "journal_stream") || got[1] != overseenRecord("MANAGER", "live") {
		t.Errorf("on record: %v", got)
	}
}

const overseenPreview = `{"event_type":"chat.agent_response","matcher":{}}`

// A preview says something about every entry it judges, so it is on record.
func TestOversightOfAPreviewIsRecorded(t *testing.T) {
	m := newOverseenChat(t)
	for range 2 {
		if rr := m.do("manager", "POST", "/api/v1/automations/preview", overseenPreview); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "overseen-reply") {
			t.Fatalf("preview: %d %s", rr.Code, rr.Body)
		}
	}
	if got := m.oversight("manager"); len(got) != 1 || got[0] != overseenRecord("MANAGER", "automation_preview") {
		t.Errorf("on record: %v", got)
	}
}

// What the client already has is not read again when it reconnects.
func TestOversightOfAResumedStream(t *testing.T) {
	m := newOverseenChat(t)
	h := NewJournalHandler(m.f.db, newTestLogger(), &emitRecorder{})
	mustExec(t, m.f.db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary) SELECT 'zz-open',workspace_id,ts,'run.started','agent','run' FROM journal_entries WHERE id='overseen-reply'`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := withWorkspaceUser(httptest.NewRequestWithContext(ctx, "GET", "/api/v1/journal/stream", nil), "manager", rbacWS, "MANAGER")
	req.Header.Set("Last-Event-ID", "zz-open")
	rec := httptest.NewRecorder()
	h.Stream(&authorityStreamWriter{ResponseRecorder: rec, afterFlush: cancel}, req)
	if got := m.oversight("manager"); len(got) != 0 || strings.Contains(rec.Body.String(), "overseen-reply") {
		t.Errorf("on record %v, sent %s", got, rec.Body)
	}
}

// The chat page asks about one chat, again and again. That is one record, about
// that chat.
func TestOversightOfOneListedChat(t *testing.T) {
	m := newOverseenChat(t)
	mustExec(t, m.f.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,visibility,status) SELECT 'other-chat',workspace_id,agent_id,created_by,mode,visibility,status FROM chats WHERE id='sweep-chat'`)
	for range 3 {
		rr := m.do("manager", "GET", "/api/v1/agents/sweep-agent/chats?chat_id=sweep-chat", "")
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"caller_can_write":false`) || strings.Contains(rr.Body.String(), "other-chat") {
			t.Fatalf("one chat: %d %s", rr.Code, rr.Body)
		}
	}
	if got := m.oversight("manager"); len(got) != 1 || got[0] != overseenRecord("MANAGER", "chat_list") {
		t.Errorf("on record: %v", got)
	}
}
