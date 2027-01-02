package episodic

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Vectors an older version stored of text recall does not return go, in batches
// and as often as asked. The entries, the other vectors and the links a
// consolidation made stay.
func TestForgetClosedVectors(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`INSERT INTO users(id,email,full_name) VALUES('u1','u1@example.test','Person');
		INSERT INTO chats(id,agent_id,workspace_id,created_by,origin) VALUES('c-person','a1','ws_test','u1','MANUAL')`)
	vector := EncodeVector([]float32{1, 0, 0, 0})
	refs := map[string]string{"a-open": `{"chat_id":"` + openChat + `"}`, "b-person": `{"chat_id":"c-person"}`, "c-none": `{}`,
		"d-gone": `{"chat_id":"c-gone"}`, "e-open": `{"chat_id":"` + openChat + `"}`, "f-person": `{"chat_id":"c-person"}`}
	for id, ref := range refs {
		insertEntry(t, db, journal.Entry{ID: id, WorkspaceID: "ws_test", AgentID: "a1", Type: journal.EntryPeerEscalation,
			Severity: journal.SeverityWarn, ActorType: journal.ActorAgent, Summary: "deployment question"})
		exec(`UPDATE journal_entries SET refs=? WHERE id=?`, ref, id)
		exec(`INSERT INTO journal_embeddings(entry_id,workspace_id,agent_id,model,dim,vector) VALUES(?,'ws_test','a1','old',4,?)`, id, vector)
	}
	exec(`INSERT INTO memory_relations(entry_id,related_entry_id,relation_kind,score) VALUES
		('a-open','e-open','similar',0.9),('a-open','b-person','similar',0.9),('b-person','a-open','similar',0.9),('a-open','b-person','supports',1)`)

	for pass, want := range []int{4, 0} {
		if n, err := forgetPass(ctx, db, 2, 0); err != nil || n != want {
			t.Fatalf("pass %d removed %d, %v; want %d", pass, n, err, want)
		}
	}
	for id := range refs {
		var dim int
		var got []byte
		if err := db.QueryRow(`SELECT dim,vector FROM journal_embeddings WHERE entry_id=?`, id).Scan(&dim, &got); err != nil {
			t.Fatal(err)
		}
		if open := id == "a-open" || id == "e-open"; open != (dim == 4 && bytes.Equal(got, vector)) || (!open && (dim != 0 || len(got) != 0)) {
			t.Errorf("%s keeps a vector of %d numbers and %d bytes", id, dim, len(got))
		}
	}
	if n := count(`SELECT COUNT(*) FROM journal_entries WHERE summary='deployment question'`); n != len(refs) {
		t.Errorf("%d entries are left of %d", n, len(refs))
	}
	if similar, other := count(`SELECT COUNT(*) FROM memory_relations WHERE relation_kind='similar'`), count(`SELECT COUNT(*) FROM memory_relations WHERE relation_kind='supports'`); similar != 1 || other != 1 {
		t.Errorf("%d likenesses and %d other links are left", similar, other)
	}

	// The indexer does not bring them back, and an answer cut short ends the pass.
	NewIndexer(db, &stubEmbedder{model: "new", dim: 4, vectors: map[string][]float32{"deployment": {1, 0, 0, 0}}}, quietLogger(), 0).sweepOnce(ctx, 10)
	if n := count(`SELECT COUNT(*) FROM journal_embeddings WHERE dim>0`); n != 2 {
		t.Errorf("%d vectors after indexing", n)
	}
	exec(`UPDATE journal_embeddings SET dim=4,vector=? WHERE entry_id='b-person'`, vector)
	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err := forgetPass(stopped, db, 2, 0); err == nil {
		t.Error("a stopped pass reports success")
	}
	if n, err := forgetPass(ctx, db, 2, 0); err != nil || n != 1 {
		t.Errorf("the next pass removed %d, %v", n, err)
	}
}

// closedVectorsDB holds four vectors of entries without a known source.
func closedVectorsDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openTestDB(t)
	for _, id := range []string{"v-1", "v-2", "v-3", "v-4"} {
		insertEntry(t, db, journal.Entry{ID: id, WorkspaceID: "ws_test", AgentID: "a1", Type: journal.EntryPeerEscalation,
			Severity: journal.SeverityWarn, ActorType: journal.ActorAgent, Summary: "zebra question"})
		if _, err := db.Exec(`UPDATE journal_entries SET refs='{}' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO journal_embeddings(entry_id,workspace_id,agent_id,model,dim,vector) VALUES(?,'ws_test','a1','old',4,?)`, id, EncodeVector([]float32{1, 0, 0, 0})); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func vectorsLeft(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT COUNT(*) FROM journal_embeddings WHERE dim=4 AND length(vector)>0`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// When it cannot be asked who reads an entry, or a batch cannot be finished, no
// vector goes, and the log says neither which entries nor why.
func TestForgetRemovesNothingOnAnError(t *testing.T) {
	for _, table := range []string{"approvals_queue", "memory_relations"} {
		db := closedVectorsDB(t)
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{`PRAGMA foreign_keys=OFF`, `DROP TABLE ` + table} {
			if _, err := conn.ExecContext(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
		_ = conn.Close()
		if n, err := forgetPass(context.Background(), db, 2, 0); err == nil || n != 0 || vectorsLeft(t, db) != 4 {
			t.Errorf("without %s: removed %d, %v, %d left", table, n, err, vectorsLeft(t, db))
		}
		var out bytes.Buffer
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ForgetClosedVectors(ctx, db, slog.New(slog.NewTextHandler(&stopWriter{&out, stop}, nil)))
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			stop()
			t.Fatal("the failure is not logged")
		}
		if got := out.String(); !strings.Contains(got, "removed=0") || strings.Contains(got, "v-1") || strings.Contains(got, "zebra") || strings.Contains(got, table) {
			t.Errorf("the log says %s", got)
		}
	}
}

// stopWriter ends the run after its first line.
type stopWriter struct {
	out  *bytes.Buffer
	stop func()
}

func (w *stopWriter) Write(p []byte) (int, error) {
	defer w.stop()
	return w.out.Write(p)
}

// Between two batches the database is free, a second pass waits its turn, and the
// end of the server ends the pass without the rest.
func TestForgetHoldsNoLongWrite(t *testing.T) {
	db := closedVectorsDB(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { _, err := forgetPass(ctx, db, 2, time.Hour); ended <- err }()
	for deadline := time.Now().Add(10 * time.Second); vectorsLeft(t, db) != 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d vectors left, want 2", vectorsLeft(t, db))
		}
	}
	write, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(write, `UPDATE journal_entries SET severity='info' WHERE id='v-4'`); err != nil {
		t.Errorf("a write between two batches: %v", err)
	}
	second, cancelSecond := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelSecond()
	if n, err := forgetPass(second, db, 2, 0); err == nil || n != 0 || vectorsLeft(t, db) != 2 {
		t.Errorf("a second pass ran beside the first: %d, %v", n, err)
	}
	stop()
	select {
	case err := <-ended:
		if err == nil || vectorsLeft(t, db) != 2 {
			t.Errorf("the stopped pass: %v, %d left", err, vectorsLeft(t, db))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pass goes on after the server ended")
	}
	if n, err := forgetPass(context.Background(), db, 2, 0); err != nil || n != 2 {
		t.Errorf("the next pass removed %d, %v", n, err)
	}
}
