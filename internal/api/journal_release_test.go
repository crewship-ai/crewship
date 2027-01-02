package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A preview answers with samples, a count and the reason nothing matched. All
// three are about entries the person may read.
func TestAutomationPreviewReadsAsItsAuthor(t *testing.T) {
	m := newJournalReaders(t)
	for _, chat := range []string{"private", "sealed"} {
		m.entry("reply-"+chat, "chat.agent_response", "", "zebra "+chat, map[string]any{"content": "zebra " + chat, "key-" + chat: 1}, map[string]any{"chat_id": chat})
	}
	h := NewAutomationHandler(m.h.db, newTestLogger())
	preview := func(user, content string) (int, int, string) {
		req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/api/v1/automations/preview",
			strings.NewReader(`{"event_type":"chat.agent_response","matcher":{"payload_equals":{"content":"`+content+`"}}}`)), user, m.ws, m.roles[user])
		rr := httptest.NewRecorder()
		h.PreviewMatch(rr, req)
		var body struct{ Scanned, Matched int }
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", user, rr.Code, rr.Body)
		}
		return body.Scanned, body.Matched, rr.Body.String()
	}
	// The chat of a private artifact is closed to managers and admins. The owner
	// of the workspace and its author read it.
	for user, want := range map[string][3]int{"manager": {1, 1, 0}, "admin": {1, 1, 0}, "test-user-id": {2, 1, 1}, "member": {0, 0, 0}} {
		scanned, private, body := preview(user, "zebra private")
		_, sealed, sealedBody := preview(user, "zebra sealed")
		if got := [3]int{scanned, private, sealed}; got != want {
			t.Errorf("%s: scanned, private, sealed %v, want %v", user, got, want)
		}
		if want[2] == 0 && strings.Contains(body+sealedBody, "reply-sealed") {
			t.Errorf("%s gets the closed entry: %s %s", user, body, sealedBody)
		}
		// Why nothing matched names keys and values of an entry.
		if _, _, why := preview(user, "nothing"); want[2] == 0 && strings.Contains(why, "sealed") {
			t.Errorf("%s is told about the closed entry: %s", user, why)
		}
	}
}

// losingWriter takes a role away right after the first entry was written.
type losingWriter struct {
	*httptest.ResponseRecorder
	entries int
	first   func()
	flushed func()
}

func (w *losingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.entries += strings.Count(string(p), "event: entry"); w.entries > 0 && w.first != nil {
		first := w.first
		w.first = nil
		first()
	}
	return n, err
}

func (w *losingWriter) Flush() { w.ResponseRecorder.Flush(); w.flushed() }

// The right to an entry is decided when it is written, not when its batch was
// read. The first case is the replay, the second a batch that came later.
func TestJournalStreamDecidesEachEntry(t *testing.T) {
	for _, live := range []bool{false, true} {
		m := newJournalReaders(t)
		notifier := &authorityStreamEmitter{emitRecorder: m.h.journal.(*emitRecorder), notify: make(chan struct{})}
		m.h.journal = notifier
		batch := func() {
			for i, id := range []string{"first-reply", "second-reply", "third-open"} {
				kind, refs := "chat.agent_response", `{"chat_id":"private"}`
				if id == "third-open" {
					kind, refs = "run.started", `{}`
				}
				m.exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,?,'agent',?,'{}',?)`,
					id, m.ws, time.Now().UTC().Add(time.Duration(i+1)*time.Second).Format("2006-01-02T15:04:05.000Z"), kind, id, refs)
			}
		}
		if !live {
			batch()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		w := &losingWriter{ResponseRecorder: httptest.NewRecorder()}
		w.first = func() { m.exec(`UPDATE workspace_members SET role='MEMBER' WHERE user_id='manager'`) }
		w.flushed = func() {
			switch {
			case strings.Contains(w.Body.String(), "third-open"):
				cancel()
			case live:
				live = false
				batch()
				close(notifier.notify)
			}
		}
		m.h.Stream(w, m.request(ctx, "manager", "/api/v1/journal/stream"))
		cancel()
		body := w.Body.String()
		if !strings.Contains(body, "first-reply") || !strings.Contains(body, "third-open") || strings.Contains(body, "second-reply") {
			t.Errorf("entries around the lost role: %s", body)
		}
	}
}

// Marking an entry says that it exists and what kind it is.
func TestJournalPriorityNeedsTheEntry(t *testing.T) {
	m := newJournalReaders(t)
	m.entry("reply-sealed", "chat.agent_response", "", "zebra", nil, map[string]any{"chat_id": "sealed"})
	for user, want := range map[string]int{"admin": http.StatusNotFound, "test-user-id": http.StatusOK} {
		req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/api/v1/journal/reply-sealed/priority", strings.NewReader(`{"priority":"pin"}`)), user, m.ws, m.roles[user])
		req.SetPathValue("id", "reply-sealed")
		rr := httptest.NewRecorder()
		m.h.SetPriority(rr, req)
		if rr.Code != want {
			t.Errorf("%s marks the closed entry: %d, want %d: %s", user, rr.Code, want, rr.Body)
		}
	}
}
