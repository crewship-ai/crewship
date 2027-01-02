package episodic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// An agent recalls a decision of the Keeper in any chat, so it gets the outcome
// and not what the operator noted.
func TestRecallOfAKeeperDecisionLeavesTheNoteOut(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	insertEntry(t, db, journal.Entry{ID: "k1", WorkspaceID: "ws_test", AgentID: "a1", Type: journal.EntryKeeperDecision, Severity: journal.SeverityWarn, ActorType: journal.ActorUser,
		Summary: "credential escalation resolved as DENY for agent a1: zebra", Payload: map[string]any{"decision": "DENY"}})
	emb := &stubEmbedder{model: "test-embed", dim: 4, vectors: map[string][]float32{"credential": {1, 0, 0, 0}}}
	NewIndexer(db, emb, quietLogger(), 0).sweepOnce(t.Context(), 10)
	q := Query{WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn, QueryText: "credential escalation", K: 5}
	dense, err := Recall(t.Context(), db, emb, q)
	if err != nil {
		t.Fatal(err)
	}
	words, err := bm25Lane(t.Context(), db, q, 5)
	if err != nil {
		t.Fatal(err)
	}
	for lane, hits := range map[string][]Hit{"meaning": dense, "words": words} {
		raw, _ := json.Marshal(hits)
		if len(hits) != 1 || hits[0].Summary != "credential escalation resolved as DENY for agent a1" || strings.Contains(string(raw), "zebra") {
			t.Errorf("%s: %s", lane, raw)
		}
	}
}
