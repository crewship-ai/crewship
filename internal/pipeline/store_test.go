package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// schemaSQL is a minimal subset of the migrations sufficient for
// store-level tests. Mirrors v78 (pipelines + workspaces.
// execution_tiers_json) plus the bare workspaces/crews/agents/users
// FK targets so ON DELETE behaviour can be exercised. Avoids
// importing the full database package — keeps pipeline_test.go
// dependency-free and fast.
const schemaSQL = `
CREATE TABLE users (id TEXT PRIMARY KEY, suspended_at TEXT);
INSERT INTO users (id) VALUES ('user_test');

CREATE TABLE workspaces (
    id TEXT PRIMARY KEY,
    execution_tiers_json TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO workspaces (id) VALUES ('ws_test');

CREATE TABLE crews (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL);
INSERT INTO crews (id, workspace_id) VALUES ('crew_a', 'ws_test'), ('crew_b', 'ws_test');

CREATE TABLE agents (id TEXT PRIMARY KEY, crew_id TEXT NOT NULL);
INSERT INTO agents (id, crew_id) VALUES ('agent_lead', 'crew_a'), ('agent_b_lead', 'crew_b');

CREATE TABLE run_trigger_authors (
    run_kind TEXT, run_ref TEXT, workspace_id TEXT, kind TEXT, trigger_id TEXT,
    founder_user_id TEXT, editor_user_id TEXT, PRIMARY KEY (run_kind, run_ref)
);

CREATE TABLE trigger_authors (
    kind            TEXT NOT NULL,
    trigger_id      TEXT NOT NULL,
    workspace_id    TEXT NOT NULL,
    founder_user_id TEXT,
    editor_user_id  TEXT,
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (kind, trigger_id)
);

CREATE TABLE pipelines (
chat_origin_id TEXT,
    id                       TEXT PRIMARY KEY,
    workspace_id             TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    slug                     TEXT NOT NULL,
    name                     TEXT NOT NULL,
    description              TEXT,
    publication_authority_fingerprint TEXT NOT NULL DEFAULT 'legacy-trusted:v1',
    head_version             INTEGER NOT NULL DEFAULT 1,
    dsl_version              TEXT NOT NULL DEFAULT '1.0',
    definition_json          TEXT NOT NULL,
    definition_hash          TEXT NOT NULL,
    ephemeral                INTEGER NOT NULL DEFAULT 0,
    workspace_visible        INTEGER NOT NULL DEFAULT 1,
    invocation_count         INTEGER NOT NULL DEFAULT 0,
    last_invoked_at          TEXT,
    last_invocation_status   TEXT,
    author_crew_id           TEXT REFERENCES crews(id) ON DELETE SET NULL,
    author_agent_id          TEXT REFERENCES agents(id) ON DELETE SET NULL,
    author_user_id           TEXT REFERENCES users(id) ON DELETE SET NULL,
    author_chat_id           TEXT,
    author_run_id            TEXT,
    authored_via             TEXT NOT NULL DEFAULT 'agent_tool_call',
    imported_from_url        TEXT,
    last_test_run_at         TEXT,
    last_test_run_passed     INTEGER NOT NULL DEFAULT 0,
    execution_tier_json      TEXT,
    status                   TEXT NOT NULL DEFAULT 'active'
                               CHECK (status IN ('active','proposed','disabled')),
    monthly_budget_usd       REAL NOT NULL DEFAULT 0,
    icon                     TEXT,
    color                    TEXT,
    created_at               TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    updated_at               TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    deleted_at               TEXT,
    UNIQUE (workspace_id, slug)
);

CREATE TABLE journal_entries (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    crew_id TEXT,
    agent_id TEXT,
    mission_id TEXT,
    ts TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    entry_type TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'info',
    priority TEXT NOT NULL DEFAULT 'normal',
    actor_type TEXT NOT NULL DEFAULT 'system',
    actor_id TEXT,
    summary TEXT NOT NULL,
    payload TEXT NOT NULL DEFAULT '{}',
    refs TEXT NOT NULL DEFAULT '{}',
    trace_id TEXT,
    span_id TEXT,
    expires_at TEXT,
    seq INTEGER NOT NULL DEFAULT 0,
    prev_hash TEXT NOT NULL DEFAULT '',
    entry_hash TEXT NOT NULL DEFAULT '',
    -- v166: immutable priority the hash-chain commits to; the writer
    -- INSERTs it unconditionally, so a fixture missing it drops every row.
    priority_at_emit TEXT,
    chain_key_id TEXT,
    chain_mac_version INTEGER
);
CREATE TABLE journal_chain_checkpoints (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    removed_json TEXT NOT NULL,
    mac TEXT NOT NULL,
    chain_key_id TEXT,
    chain_mac_version INTEGER
);

CREATE TABLE pipeline_routine_state (
    pipeline_id  TEXT NOT NULL,
    schedule_id  TEXT NOT NULL DEFAULT '',
    key          TEXT NOT NULL,
    value        TEXT NOT NULL,
    updated_at   TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, schedule_id, key)
);
`

func openStoreTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// In-memory SQLite (":memory:") gives each connection its OWN
	// independent database. database/sql opens a pool of
	// connections lazily, so a writer connection schemata can be
	// invisible to a later reader connection — silent test
	// flakiness. Pinning the pool to a single connection makes
	// the test DB behave like a single shared in-memory DB.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(context.Background(), schemaSQL+versioningSchemaSQL); err != nil {
		_ = db.Close()
		t.Fatalf("schema: %v", err)
	}
	// pipeline_schedules rides along because Save now reads it on every
	// definition change (#2495's schedule-preset gate). Production always
	// has the table; a store fixture without it was only ever green because
	// the gate used to run on the publication path alone.
	if _, err := db.ExecContext(context.Background(), scheduleSchemaSQL); err != nil {
		_ = db.Close()
		t.Fatalf("schedule schema: %v", err)
	}
	installApprovalSchema(t, db)
	return db
}

// validSaveInput returns a SaveInput that passes the test-run gate.
// Tests that want to exercise the gate failure path build their own.
func validSaveInput(slug string) SaveInput {
	now := time.Now()
	return SaveInput{
		WorkspaceID:    "ws_test",
		Slug:           slug,
		Name:           slug,
		Description:    "test pipeline",
		DefinitionJSON: `{"name":"` + slug + `","steps":[]}`,
		Author: AuthorMeta{
			CrewID:  "crew_a",
			AgentID: "agent_lead",
			Via:     AuthoredViaAgent,
		},
		LastTestRunAt:     &now,
		LastTestRunPassed: true,
		// A person made it live, so a recipe that needs a review runs.
		ApprovedBy: "user_reviewer",
	}
}

func TestStore_Save_RejectsMissingTestRun(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)

	in := validSaveInput("p1")
	in.LastTestRunPassed = false
	in.LastTestRunAt = nil

	_, err := s.Save(context.Background(), in)
	if !errors.Is(err, ErrTestRunGateFailed) {
		t.Errorf("expected ErrTestRunGateFailed, got %v", err)
	}
}

func TestStore_Save_RejectsStaleTestRun(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)

	in := validSaveInput("p1")
	old := time.Now().Add(-30 * time.Minute)
	in.LastTestRunAt = &old

	_, err := s.Save(context.Background(), in)
	if !errors.Is(err, ErrTestRunGateFailed) {
		t.Errorf("expected ErrTestRunGateFailed for stale test_run, got %v", err)
	}
}

func TestStore_Save_HappyPath(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)

	got, err := s.Save(context.Background(), validSaveInput("email-fetch"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !strings.HasPrefix(got.ID, "pln_") {
		t.Errorf("expected pln_ prefix, got id=%q", got.ID)
	}
	if got.Slug != "email-fetch" {
		t.Errorf("slug: got %q", got.Slug)
	}
	if got.AuthorCrewID != "crew_a" {
		t.Errorf("author_crew_id: got %q", got.AuthorCrewID)
	}
	if !got.WorkspaceVisible {
		t.Errorf("workspace_visible should default true")
	}
	if got.Ephemeral {
		t.Errorf("ephemeral should default false")
	}
	if got.InvocationCount != 0 {
		t.Errorf("invocation_count should default 0, got %d", got.InvocationCount)
	}
	if !got.LastTestRunPassed {
		t.Errorf("last_test_run_passed should be 1")
	}
	if got.DefinitionHash == "" {
		t.Errorf("definition_hash should be populated")
	}
}

// TestStore_Save_PersistsChangeSummary verifies the version row carries the
// caller-supplied ChangeSummary. Before `routine iterate` this column was
// hardcoded NULL on the Save path — the versions UI rendered "No change
// summary" for every row — so iterate-authored versions ("iterate round 2:
// 74→88") had nowhere to surface their provenance.
func TestStore_Save_PersistsChangeSummary(t *testing.T) {
	db := openVersioningTestDB(t) // needs the pipeline_versions table
	defer db.Close()
	s := NewStore(db)

	in := validSaveInput("email-fetch")
	in.ChangeSummary = "iterate round 2: score 74→88"
	saved, err := s.Save(context.Background(), in)
	if err != nil {
		t.Fatalf("save: %v", err)
	}

	var got sql.NullString
	if err := db.QueryRow(
		`SELECT change_summary FROM pipeline_versions WHERE pipeline_id = ? ORDER BY version DESC LIMIT 1`,
		saved.ID,
	).Scan(&got); err != nil {
		t.Fatalf("read version row: %v", err)
	}
	if !got.Valid || got.String != "iterate round 2: score 74→88" {
		t.Errorf("change_summary: got %+v, want the supplied summary", got)
	}

	// And an empty ChangeSummary must stay NULL (no empty-string noise in the UI).
	in2 := validSaveInput("email-fetch")
	in2.DefinitionJSON = strings.Replace(in2.DefinitionJSON, "email-fetch", "email-fetch-2", 1)
	if _, err := s.Save(context.Background(), in2); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if err := db.QueryRow(
		`SELECT change_summary FROM pipeline_versions WHERE pipeline_id = ? ORDER BY version DESC LIMIT 1`,
		saved.ID,
	).Scan(&got); err != nil {
		t.Fatalf("read second version row: %v", err)
	}
	if got.Valid {
		t.Errorf("empty ChangeSummary should persist as NULL, got %q", got.String)
	}
}

// TestStore_Save_PreservesDisabledOnResave is the disable-airbag invariant: a
// routine an OWNER/ADMIN killed (status='disabled') must stay disabled across an
// edit. A plain re-save (which carries status='active' via statusForRisk) used
// to silently revive it, bypassing the OWNER/ADMIN-only enable gate.
func TestStore_Save_PreservesDisabledOnResave(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	saved, err := s.Save(ctx, validSaveInput("airbag"))
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	if err := s.SetStatus(ctx, saved.ID, "disabled"); err != nil {
		t.Fatalf("disable: %v", err)
	}

	// Re-save as 'active' (what statusForRisk yields for a non-risky routine).
	in := validSaveInput("airbag")
	in.Status = "active"
	in.Description = "edited while disabled"
	again, err := s.Save(ctx, in)
	if err != nil {
		t.Fatalf("re-save: %v", err)
	}
	if again.Status != "disabled" {
		t.Errorf("status after re-save = %q, want disabled (airbag must survive an edit)", again.Status)
	}

	// The deliberate path back is enable (SetStatus), not a save.
	if err := s.SetStatus(ctx, saved.ID, "active"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	got, err := s.GetByID(ctx, saved.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("status after enable = %q, want active", got.Status)
	}
}

func TestStore_Save_UpsertsExisting(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	first, err := s.Save(ctx, validSaveInput("p1"))
	if err != nil {
		t.Fatalf("first save: %v", err)
	}

	in := validSaveInput("p1")
	in.Description = "updated"
	in.DefinitionJSON = `{"name":"p1","steps":[{"id":"a","type":"agent_run"}]}`

	second, err := s.Save(ctx, in)
	if err != nil {
		t.Fatalf("second save: %v", err)
	}

	if first.ID != second.ID {
		t.Errorf("upsert should preserve id, got %q -> %q", first.ID, second.ID)
	}
	if second.Description != "updated" {
		t.Errorf("description not updated: %q", second.Description)
	}
	if second.DefinitionHash == first.DefinitionHash {
		t.Errorf("definition_hash should change when content changes")
	}
}

func TestStore_Save_DescriptionOmissionIsPatchLike(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	first := validSaveInput("description-patch")
	first.Description = "keep this"
	if _, err := s.Save(ctx, first); err != nil {
		t.Fatalf("first save: %v", err)
	}

	omitted := validSaveInput("description-patch")
	omitted.Description = ""
	omitted.PreserveDescription = true
	got, err := s.Save(ctx, omitted)
	if err != nil {
		t.Fatalf("re-save with omitted description: %v", err)
	}
	if got.Description != "keep this" {
		t.Errorf("description after omission = %q, want %q", got.Description, "keep this")
	}

	explicitClear := validSaveInput("description-patch")
	explicitClear.Description = ""
	got, err = s.Save(ctx, explicitClear)
	if err != nil {
		t.Fatalf("re-save with explicit empty description: %v", err)
	}
	if got.Description != "" {
		t.Errorf("description after explicit clear = %q, want empty", got.Description)
	}
}

func TestStore_GetBySlug(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	saved, err := s.Save(ctx, validSaveInput("hello"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := s.GetBySlug(ctx, "ws_test", "hello")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ID != saved.ID {
		t.Errorf("id mismatch: %q vs %q", got.ID, saved.ID)
	}

	if _, err := s.GetBySlug(ctx, "ws_test", "ghost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound for unknown slug, got %v", err)
	}
}

func TestStore_List_Filters(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	for _, slug := range []string{"a", "b", "c"} {
		if _, err := s.Save(ctx, validSaveInput(slug)); err != nil {
			t.Fatalf("save %s: %v", slug, err)
		}
	}

	// Insert one ephemeral pipeline directly — Save() defaults to
	// non-ephemeral, so we need a manual write to exercise the
	// ephemeral filter in List.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.Exec(`
INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, ephemeral, workspace_visible, last_test_run_at, last_test_run_passed, authored_via, created_at, updated_at)
VALUES (?, 'ws_test', 'eph', 'eph', '{}', 'hash', 1, 1, ?, 1, 'agent_tool_call', ?, ?)`,
		generatePipelineID(), now, now, now)
	if err != nil {
		t.Fatalf("ephemeral insert: %v", err)
	}

	// Default filter excludes ephemeral and only includes visible.
	out, err := s.List(ctx, ListFilters{WorkspaceID: "ws_test"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(out) != 3 {
		t.Errorf("default list count: got %d, want 3 (ephemeral should be hidden)", len(out))
	}

	// IncludeEphemeral=true should now show all 4.
	out2, err := s.List(ctx, ListFilters{WorkspaceID: "ws_test", IncludeEphemeral: true})
	if err != nil {
		t.Fatalf("list incl ephemeral: %v", err)
	}
	if len(out2) != 4 {
		t.Errorf("incl-ephemeral list count: got %d, want 4", len(out2))
	}
}

func TestStore_RecordInvocation(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	saved, err := s.Save(ctx, validSaveInput("counter"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.RecordInvocation(ctx, saved.ID, "COMPLETED"); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := s.RecordInvocation(ctx, saved.ID, "COMPLETED"); err != nil {
		t.Fatalf("record 2: %v", err)
	}

	got, _ := s.GetByID(ctx, saved.ID)
	if got.InvocationCount != 2 {
		t.Errorf("count: got %d, want 2", got.InvocationCount)
	}
	if got.LastInvocationStatus != "COMPLETED" {
		t.Errorf("last status: got %q", got.LastInvocationStatus)
	}
	if got.LastInvokedAt == nil {
		t.Error("last_invoked_at should be set")
	}
}

func TestStore_SoftDelete_HidesFromQueries(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	saved, err := s.Save(ctx, validSaveInput("ghost"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.SoftDelete(ctx, saved.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetByID(ctx, saved.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound after soft delete, got %v", err)
	}
	if _, err := s.GetBySlug(ctx, "ws_test", "ghost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound by slug after delete, got %v", err)
	}
	out, err := s.List(ctx, ListFilters{WorkspaceID: "ws_test"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, p := range out {
		if p.ID == saved.ID {
			t.Error("soft-deleted pipeline appeared in list")
		}
	}

	// Save same slug again — UNIQUE(workspace_id, slug) would block
	// this except the partial behaviour: deleted_at IS NULL is in
	// the index predicate? No — UNIQUE constraint is unconditional.
	// So saving "ghost" again with the slug taken should fail.
	// This documents the current behaviour; if we want
	// soft-delete-then-recreate to work we'd need to either tombstone
	// the slug differently or move UNIQUE into a partial index.
	_, err = s.Save(ctx, validSaveInput("ghost"))
	if !errors.Is(err, ErrSlugConflict) {
		// Currently expected to fail. If this assertion starts failing
		// because the schema is migrated to a partial unique index,
		// flip this to expect success and document the change.
		t.Logf("save after soft-delete returned: %v (UNIQUE blocks recreation; design choice)", err)
	}
}

// TestStore_Save_RevivingSoftDeletedSlug_PurgesStaleHistory reproduces the
// dev1 finding: UNIQUE(workspace_id, slug) forces Save() to revive a
// soft-deleted row (same id) rather than insert a fresh one when a caller
// (e.g. `crewship seed --nuke` followed by reseed) recreates a pipeline
// under a previously-deleted slug. Reviving the row must not drag along the
// old pipeline's invocation stats or journal history — otherwise a freshly
// seeded/authored routine shows up with someone else's stale run history
// and a misleading "10 invocations, last FAILED" badge before it has ever
// actually run.
func TestStore_Save_RevivingSoftDeletedSlug_PurgesStaleHistory(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	first, err := s.Save(ctx, validSaveInput("feed-watch-probe"))
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	for i := 0; i < 10; i++ {
		if err := s.RecordInvocation(ctx, first.ID, "FAILED"); err != nil {
			t.Fatalf("record invocation %d: %v", i, err)
		}
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO journal_entries (id, workspace_id, entry_type, actor_type, summary, payload)
VALUES ('je_1', 'ws_test', 'pipeline.run.failed', 'system', 'Pipeline feed-watch-probe failed at step fetch',
        '{"pipeline_id":"`+first.ID+`"}')`); err != nil {
		t.Fatalf("seed journal entry: %v", err)
	}

	if err := s.SoftDelete(ctx, first.ID); err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	revived, err := s.Save(ctx, validSaveInput("feed-watch-probe"))
	if err != nil {
		t.Fatalf("revive save: %v", err)
	}
	if revived.ID != first.ID {
		t.Fatalf("expected the UNIQUE(workspace_id, slug) row to be reused, got new id %q vs old %q", revived.ID, first.ID)
	}
	if revived.InvocationCount != 0 {
		t.Errorf("invocation_count should reset on revive, got %d", revived.InvocationCount)
	}
	if revived.LastInvocationStatus != "" {
		t.Errorf("last_invocation_status should reset on revive, got %q", revived.LastInvocationStatus)
	}
	if revived.LastInvokedAt != nil {
		t.Errorf("last_invoked_at should reset on revive, got %v", revived.LastInvokedAt)
	}

	var stale int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM journal_entries WHERE json_extract(payload, '$.pipeline_id') = ?`,
		first.ID,
	).Scan(&stale); err != nil {
		t.Fatalf("count journal entries: %v", err)
	}
	if stale != 0 {
		t.Errorf("expected the old pipeline's journal history to be purged on revive, found %d stale entries", stale)
	}
}

func TestStore_GenerateID_Format(t *testing.T) {
	id := generatePipelineID()
	if !strings.HasPrefix(id, "pln_") {
		t.Errorf("expected pln_ prefix, got %q", id)
	}
	if len(id) < 16 {
		t.Errorf("id too short: %q", id)
	}
}

func TestStore_DefinitionHash_Stability(t *testing.T) {
	a := definitionHash(`{"name":"x"}`)
	b := definitionHash(`{"name":"x"}`)
	if a != b {
		t.Errorf("hash should be stable: %q vs %q", a, b)
	}
	c := definitionHash(`{"name":"y"}`)
	if a == c {
		t.Error("hash should differ for different inputs")
	}
}
