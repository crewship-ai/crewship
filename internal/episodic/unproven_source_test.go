package episodic

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Text that does not prove where it came from never becomes a vector, and
// neither lane returns it, not even by a vector an older version stored.
func TestRecall_LeavesUnprovenTextOut(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if _, err := db.Exec(`INSERT INTO users(id,email,full_name) VALUES('u1','u1@example.test','Person');
		INSERT INTO chats(id,agent_id,workspace_id,created_by,origin) VALUES('c-person','a1','ws_test','u1','MANUAL')`); err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{"none": `{}`, "gone": `{"chat_id":"c-gone"}`, "question-gone": `{"escalation_id":"q-gone"}`,
		"person": `{"chat_id":"c-person"}`, "open": `{"chat_id":"` + openChat + `"}`}
	for id, ref := range refs {
		insertEntry(t, db, journal.Entry{ID: id, WorkspaceID: "ws_test", AgentID: "a1", Type: journal.EntryPeerEscalation,
			Severity: journal.SeverityWarn, ActorType: journal.ActorAgent, Summary: "deployment question"})
		if _, err := db.Exec(`UPDATE journal_entries SET refs=? WHERE id=?`, ref, id); err != nil {
			t.Fatal(err)
		}
	}
	emb := &stubEmbedder{model: "test-embed", dim: 4, vectors: map[string][]float32{"deployment": {1, 0, 0, 0}}}
	q := Query{WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn, QueryText: "deployment", K: 10}
	onlyOpen := func(lane string, hits []Hit, err error) {
		t.Helper()
		if err != nil || len(hits) != 1 || hits[0].EntryID != "open" {
			t.Errorf("%s = %v, err %v; want [open]", lane, entryIDs(hits), err)
		}
	}

	NewIndexer(db, emb, quietLogger(), 0).sweepOnce(ctx, 10)
	for id := range refs {
		var dim int
		if err := db.QueryRow(`SELECT dim FROM journal_embeddings WHERE entry_id=?`, id).Scan(&dim); err != nil || (dim > 0) != (id == "open") {
			t.Errorf("%s: embedding dim = %d, err %v", id, dim, err)
		}
	}
	if _, err := db.Exec(`UPDATE journal_embeddings SET dim=4,vector=?`, EncodeVector([]float32{1, 0, 0, 0})); err != nil {
		t.Fatal(err)
	}
	hits, err := Recall(ctx, db, emb, q)
	onlyOpen("dense lane", hits, err)
	hits, err = bm25Lane(ctx, db, q, 10)
	onlyOpen("sparse lane", hits, err)
	hits, err = HybridRecall(ctx, db, emb, q)
	onlyOpen("hybrid recall", hits, err)
}
