package episodic

// Coverage tests for hybrid.go's bm25Lane — the sparse FTS5 retrieval
// lane, exercised end to end against the migrated journal_entries_fts table.

import (
	"context"
	"database/sql"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// dropFTS leaves a database without the full-text table, so only the dense
// lane can answer.
func dropFTS(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DROP TRIGGER journal_entries_ai; DROP TRIGGER journal_entries_ad; DROP TRIGGER journal_entries_au; DROP TABLE journal_entries_fts`); err != nil {
		t.Fatal(err)
	}
}

func TestBM25Lane_ScopeOwn_RanksKeywordMatch(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	insertEntry(t, db, journal.Entry{
		ID: "e1", WorkspaceID: "ws_test", AgentID: "a1",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "deployment rollback failed on prod"})
	insertEntry(t, db, journal.Entry{
		ID: "e2", WorkspaceID: "ws_test", AgentID: "a1",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "lunch order arrived"})
	// Same workspace, different agent — must be excluded by ScopeOwn.
	insertEntry(t, db, journal.Entry{
		ID: "e3", WorkspaceID: "ws_test", AgentID: "a2",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "deployment of the new build"})

	hits, err := bm25Lane(ctx, db, Query{
		WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn,
		QueryText: "deployment failure",
	}, 10)
	if err != nil {
		t.Fatalf("bm25Lane: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected exactly 1 hit (own agent, keyword match), got %d: %v", len(hits), entryIDs(hits))
	}
	h := hits[0]
	if h.EntryID != "e1" {
		t.Errorf("hit = %s, want e1", h.EntryID)
	}
	if h.EntryType != string(journal.EntryPeerEscalation) {
		t.Errorf("entry type = %q", h.EntryType)
	}
	if h.AgentID != "a1" {
		t.Errorf("agent id = %q, want a1", h.AgentID)
	}
	if h.Score <= 0 || h.Score > 1 {
		t.Errorf("normalised bm25 score out of (0,1]: %v", h.Score)
	}
	if h.Age <= 0 {
		t.Errorf("age should be positive, got %v", h.Age)
	}
}

func TestBM25Lane_ScopeCrewShared(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	insertEntry(t, db, journal.Entry{
		ID: "c1", WorkspaceID: "ws_test", CrewID: "crew_a", AgentID: "a1",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "database migration stuck"})
	insertEntry(t, db, journal.Entry{
		ID: "c2", WorkspaceID: "ws_test", CrewID: "crew_b", AgentID: "a2",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "database migration finished"})

	hits, err := bm25Lane(ctx, db, Query{
		WorkspaceID: "ws_test", CrewID: "crew_a", Scope: ScopeCrewShared,
		QueryText: "database migration",
	}, 10)
	if err != nil {
		t.Fatalf("bm25Lane: %v", err)
	}
	if len(hits) != 1 || hits[0].EntryID != "c1" {
		t.Fatalf("crew scope leak: got %v, want [c1]", entryIDs(hits))
	}
}

func TestBM25Lane_ScopeValidationErrors(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	cases := []struct {
		name string
		q    Query
	}{
		{"own_without_agent", Query{WorkspaceID: "ws_test", Scope: ScopeOwn, QueryText: "anything"}},
		{"crew_without_crew", Query{WorkspaceID: "ws_test", Scope: ScopeCrewShared, QueryText: "anything"}},
		{"unknown_scope", Query{WorkspaceID: "ws_test", Scope: Scope("bogus"), QueryText: "anything"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := bm25Lane(ctx, db, c.q, 5); err == nil {
				t.Errorf("expected error for %s", c.name)
			}
		})
	}
}

func TestBM25Lane_EmptyQueryTextSkips(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	// "a" collapses to an empty FTS term (single-char words dropped) →
	// the lane must return (nil, nil) without touching the DB.
	hits, err := bm25Lane(context.Background(), db, Query{
		WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn, QueryText: "a !",
	}, 5)
	if err != nil {
		t.Fatalf("empty match term should be a no-op, got %v", err)
	}
	if hits != nil {
		t.Errorf("expected nil hits, got %v", entryIDs(hits))
	}
}

func TestHybridRecall_FusesDenseAndSparseLanes(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	insertEntry(t, db, journal.Entry{
		ID: "h1", WorkspaceID: "ws_test", AgentID: "a1",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "deploy pipeline exploded"})
	insertEntry(t, db, journal.Entry{
		ID: "h2", WorkspaceID: "ws_test", AgentID: "a1",
		Type: journal.EntryPeerEscalation, Severity: journal.SeverityWarn,
		ActorType: journal.ActorAgent, Summary: "weekly report shipped"})

	emb := &stubEmbedder{model: "t", dim: 4, vectors: map[string][]float32{
		"deploy": {1, 0, 0, 0},
	}}
	NewIndexer(db, emb, quietLogger(), 0).sweepOnce(ctx, 10)

	hits, err := HybridRecall(ctx, db, emb, Query{
		WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn,
		QueryText: "deploy pipeline", K: 2,
	})
	if err != nil {
		t.Fatalf("HybridRecall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected fused hits")
	}
	// h1 matches both lanes (dense via stub vector, sparse via keyword)
	// so RRF must put it first.
	if hits[0].EntryID != "h1" {
		t.Errorf("top fused hit = %s, want h1", hits[0].EntryID)
	}
}

// Entries of earlier versions quote a failed setup command. A recall that matched
// them would confirm a guess about words nobody is shown.
func TestBM25Lane_SetupFailuresAreNotRecalled(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	for i, kind := range []journal.EntryType{journal.EntryProvisioningFailed, journal.EntryProvisioningBuildFailed, journal.EntryProvisioningStep, journal.EntryPeerEscalation} {
		insertEntry(t, db, journal.Entry{ID: []string{"failed", "build", "step", "other"}[i], WorkspaceID: "ws_test", AgentID: "a1",
			Type: kind, Severity: journal.SeverityError, ActorType: journal.ActorAgent, Summary: "zebra", Payload: map[string]any{"error": "setup --key zebra"}})
	}
	// A routine that could not start its crew quoted the same in its own error.
	insertEntry(t, db, journal.Entry{ID: "run", WorkspaceID: "ws_test", AgentID: "a1", Type: journal.EntryPipelineRunFailed, Severity: journal.SeverityError,
		ActorType: journal.ActorAgent, Summary: "ended", Payload: map[string]any{"error_message": "ensure container: provisioning crew c1 failed: setup --key zebra"}})
	hits, err := bm25Lane(context.Background(), db, Query{WorkspaceID: "ws_test", AgentID: "a1", Scope: ScopeOwn, QueryText: "zebra"}, 10)
	if err != nil || len(hits) != 1 || hits[0].EntryID != "other" {
		t.Errorf("recall finds %v %v", entryIDs(hits), err)
	}
}
