package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

func approveCalledRoutines(t *testing.T, db *sql.DB) { approveStoredRoutines(t, db) }

// Called from a private chat, a routine stays private at every depth, for owners
// too, before and after retention deleted the run.
func TestInboxHidesWhatRoutinesCalledFromAChatWrite(t *testing.T) {
	c := newChatRuns(t)
	db := c.journalReaders.h.db
	tell := `{"id":"tell","type":"notify","notify":{"to":"workspace","title":"MARK title","body":"MARK body"}}`
	c.routine("third", tell)
	c.routine("second", tell+`,{"id":"call","type":"call_pipeline","pipeline_slug":"third"}`)
	c.routine("first", `{"id":"call","type":"call_pipeline","pipeline_slug":"second"}`)
	res := c.start("first", "asked-in-authors", "x")
	check := func(when, reads string) {
		t.Helper()
		rows, err := db.Query(`SELECT id FROM inbox_items WHERE kind='message' AND source_id LIKE ?||':%'`, res.RunID)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil || len(ids) != 2 {
			t.Fatalf("%s: messages %v, %v", when, ids, err)
		}
		h := NewInboxHandler(db, newTestLogger(), nil)
		for user, role := range c.roles {
			if user == "outsider" {
				continue
			}
			for _, id := range ids {
				req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/inbox/x", nil), user, c.ws, role)
				req.SetPathValue("id", id)
				rec := httptest.NewRecorder()
				h.Get(rec, req)
				if text := strings.Contains(rec.Body.String(), "MARK body"); rec.Code != http.StatusOK || text != (user == reads) {
					t.Errorf("%s: %s reads the message: %v (%d %s)", when, user, text, rec.Code, rec.Body)
				}
			}
		}
	}
	check("before retention", "author")
	execOrFatal(t, db, `UPDATE pipeline_runs SET started_at='`+expiredRunStart+`' WHERE id=?`, res.RunID)
	if _, err := pipeline.SweepRunRetention(t.Context(), db, nil, c.ws, 90, 0); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE id=?`, res.RunID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d runs left, %v", left, err)
	}
	check("after retention", "author")
	execOrFatal(t, db, `UPDATE chats SET created_by='participant' WHERE id='authors'`)
	check("after the chat changed hands", "participant")
}

// The recipe of a called routine can come from a private chat. The run of the
// workspace that called it decides about the message, as it does about the
// output of its steps. That opens the message and nothing of the chat.
func TestInboxMessageOfARecipeFromAChatDoesNotOpenTheChat(t *testing.T) {
	c := newChatRuns(t)
	db := c.journalReaders.h.db
	c.routine("second", `{"id":"tell","type":"notify","notify":{"to":"workspace","title":"MARK title","body":"MARK body"}}`)
	c.routine("first", `{"id":"call","type":"call_pipeline","pipeline_slug":"second"}`)
	execOrFatal(t, db, `UPDATE pipelines SET chat_origin_id='asked-in-authors' WHERE id='p-second'`)
	// The chat is open to its author and, as every chat a person started, to
	// owners and admins. The message changes nothing about that.
	mayOpenChat := func(when string) {
		t.Helper()
		for user, role := range c.roles {
			want := user == "author" || user != "outsider" && (role == "OWNER" || role == "ADMIN")
			if open, err := chataudience.CanReadInWorkspace(t.Context(), db, "authors", user, c.ws); err != nil || open != want {
				t.Errorf("%s: %s reads the chat: %v, %v, want %v", when, user, open, err, want)
			}
		}
	}
	mayOpenChat("before the run")
	res, err := c.exec.Run(t.Context(), pipeline.RunInput{PipelineID: "p-first", WorkspaceID: c.ws, Mode: pipeline.ModeRun, InvokingUserID: "manager", TriggeredVia: pipeline.TriggeredViaManual})
	if err != nil || res.Status != "COMPLETED" {
		t.Fatalf("run: %+v, %v", res, err)
	}
	check := func(when string) {
		t.Helper()
		var id string
		if err := db.QueryRow(`SELECT id FROM inbox_items WHERE kind='message' AND source_id LIKE ?||':%'`, res.RunID).Scan(&id); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		h := NewInboxHandler(db, newTestLogger(), nil)
		for user, role := range c.roles {
			if user == "outsider" {
				continue
			}
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/inbox/x", nil), user, c.ws, role)
			req.SetPathValue("id", id)
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			body := rec.Body.String()
			if text := strings.Contains(body, "MARK body"); rec.Code != http.StatusOK || text != (user != "guest") {
				t.Errorf("%s: %s reads the message: %v (%d %s)", when, user, text, rec.Code, body)
			}
			if strings.Contains(body, "authors") {
				t.Errorf("%s: the message names the chat to %s: %s", when, user, body)
			}
		}
		mayOpenChat(when)
	}
	check("before retention")
	execOrFatal(t, db, `UPDATE pipeline_runs SET started_at='`+expiredRunStart+`' WHERE id=?`, res.RunID)
	if _, err := pipeline.SweepRunRetention(t.Context(), db, nil, c.ws, 90, 0); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE id=?`, res.RunID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d runs left, %v", left, err)
	}
	check("after retention")
}
