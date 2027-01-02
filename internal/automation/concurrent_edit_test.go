package automation

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// Queue both edits behind the same connection. If Update releases it
// between reading and writing, the other edit gets to read the old row.
func TestStoreConcurrentRenameAndAction(t *testing.T) {
	st, db := newStore(t)
	seedWorkspace(t, db, "ws", "pl", "triage")
	seedWorkspace(t, db, "ws", "other", "review")
	testutil.MustExec(t, db, "INSERT INTO users (id,email) VALUES ('owner','owner@example.com'),('editor','editor@example.com')")
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := sample("ws", "original")
	a.SavedByUserID = "owner"
	created, err := st.Create(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if _, err := st.Update(ctx, "ws", created.ID, Patch{Name: &a.Name, Action: &a.Action, SavedByUserID: "owner"}); err != nil {
			t.Fatal(err)
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}

		waits := db.Stats().WaitCount
		results := make(chan error, 2)
		name := "renamed"
		for i, p := range []Patch{{Name: &name, SavedByUserID: "owner"}, {SavedByUserID: "editor", Action: &Action{RoutineSlug: "review"}}} {
			go func() {
				_, err := st.Update(ctx, "ws", created.ID, p)
				results <- err
			}()
			for db.Stats().WaitCount < waits+int64(i+1) {
				select {
				case <-ctx.Done():
					conn.Close()
					t.Fatal("edits did not queue")
				case <-time.After(time.Millisecond):
				}
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		got, err := st.Get(ctx, "ws", created.ID)
		if err != nil {
			t.Fatal(err)
		}
		var editor string
		if err := db.QueryRowContext(ctx, "SELECT editor_user_id FROM trigger_authors WHERE kind='automation' AND trigger_id=?", created.ID).Scan(&editor); err != nil {
			t.Fatal(err)
		}
		if got.Name != name || got.Action.RoutineSlug != "review" || editor != "editor" {
			t.Errorf("after both edits: name=%q routine=%q editor=%q, want renamed, review and editor", got.Name, got.Action.RoutineSlug, editor)
		}
	}
}
