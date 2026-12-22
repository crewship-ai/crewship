package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// delegate lets this person ask one agent in a chat, which hands the work to
// the page's agent: the second run names no person, only where it came from.
func (f *pageProjectPersonFixture) delegate(t *testing.T, id, person, trigger string) (origin string) {
	t.Helper()
	db := f.h.db
	mustExec(t, db, `INSERT OR IGNORE INTO agents(id,workspace_id,crew_id,name,slug) VALUES('asked',?,?,'Asked','asked')`, f.ws, f.crew)
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,'asked',?,'private')`, "chat-"+id, f.ws, person)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "chat-"+id, person, nil)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v %v", receipt, err)
	}
	asked := *f
	asked.agent = "asked"
	asked.journal(t, "asked-"+id, "run.started", map[string]any{"trigger_type": "USER", "host_admitted": true, "chat_id": "chat-" + id, "trigger_message_id": "msg-" + id, "human_authority": receipt})
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	from, err := runauthority.CaptureOrigin(t.Context(), tx, "asked-"+id, "asked", f.ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.journal(t, id, "run.started", map[string]any{"trigger_type": trigger, "host_admitted": true, "chat_id": "work-" + id, "chat_origin_id": from.ID})
	return from.ID
}

// Work handed from agent to agent stays the work of the person who asked.
func TestPageProjectFollowsThePersonThroughDelegation(t *testing.T) {
	for _, trigger := range []string{"ASSIGNMENT", "PEER_QUERY", "ROUTINE"} {
		for person, want := range map[string]int{"insider": 200, "editor": 200, "outsider": 403, "boss": 403} {
			t.Run(trigger+"/"+person, func(t *testing.T) {
				f := newPageProjectPersonFixture(t)
				f.delegate(t, "r1", person, trigger)
				read, save := f.call("read", "health", 0), f.call("save", "health", 1)
				if read.Code != want || save.Code != want {
					t.Errorf("read %d, save %d, want %d: %s %s", read.Code, save.Code, want, read.Body, save.Body)
				}
				audits := 0
				if want == 200 {
					audits = 1
				}
				if r, w := f.audited(t, person, "read"), f.audited(t, person, "write"); r != audits || w != audits {
					t.Errorf("audited %d reads and %d writes, want %d", r, w, audits)
				}
			})
		}
	}
}
