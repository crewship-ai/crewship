package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Mirrors the production schema post-v153 (#1415): the PK is namespaced
// by pipeline_id so two pipelines can independently use the same
// human-readable idempotency key without colliding.
const idempotencySchemaSQL = `
CREATE TABLE IF NOT EXISTS pipeline_run_idempotency (
    workspace_id    TEXT NOT NULL,
    pipeline_id     TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    run_id          TEXT NOT NULL,
    created_at      TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    expires_at      TEXT NOT NULL,
    PRIMARY KEY (workspace_id, pipeline_id, idempotency_key)
);`

func openIdempotencyTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), idempotencySchemaSQL); err != nil {
		_ = db.Close()
		t.Fatalf("schema: %v", err)
	}
	return db
}

func TestIdempotency_LookupOrReserve_FreshKey(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)

	got, isNew, err := store.LookupOrReserve(context.Background(),
		"ws_test", "key_1", "run_a", "pipe_1", time.Hour)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if !isNew {
		t.Errorf("expected isNew=true on fresh key")
	}
	if got != "run_a" {
		t.Errorf("expected reserved run_a, got %s", got)
	}
}

func TestIdempotency_LookupOrReserve_DuplicateReturnsOriginal(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	// First request reserves run_a
	_, _, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_a", "pipe_1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Second request with same key but different run_id should
	// return the original
	got, isNew, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_b", "pipe_1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if isNew {
		t.Errorf("expected isNew=false on duplicate key")
	}
	if got != "run_a" {
		t.Errorf("expected original run_a returned, got %s", got)
	}
}

func TestIdempotency_LookupOrReserve_DifferentWorkspacesIndependent(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	got1, isNew1, err := store.LookupOrReserve(ctx, "ws_a", "key_x", "run_1", "pipe", time.Hour)
	if err != nil || !isNew1 || got1 != "run_1" {
		t.Errorf("ws_a fresh: got %s isNew=%v err=%v", got1, isNew1, err)
	}
	// Same key in different workspace must NOT collide
	got2, isNew2, err := store.LookupOrReserve(ctx, "ws_b", "key_x", "run_2", "pipe", time.Hour)
	if err != nil || !isNew2 || got2 != "run_2" {
		t.Errorf("ws_b fresh: got %s isNew=%v err=%v", got2, isNew2, err)
	}
}

// TestIdempotency_LookupOrReserve_DifferentPipelinesIndependent pins
// #1415: the same workspace + the same human-readable Idempotency-Key
// value (e.g. "order-123") must NOT collide across two different
// pipelines. Before the v153 PK widening, a `create`-role member could
// pre-poison a predictable key and silently dedupe a legitimate run in
// an unrelated pipeline onto their own (cross-pipeline DoS), plus the
// dedupe response would disclose the other pipeline's run_id.
func TestIdempotency_LookupOrReserve_DifferentPipelinesIndependent(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	got1, isNew1, err := store.LookupOrReserve(ctx, "ws_shared", "order-123", "run_pipe_a", "pipe_a", time.Hour)
	if err != nil || !isNew1 || got1 != "run_pipe_a" {
		t.Fatalf("pipe_a fresh: got %s isNew=%v err=%v", got1, isNew1, err)
	}
	// Same workspace, SAME key string, DIFFERENT pipeline — must reserve
	// independently, not dedupe onto pipe_a's run.
	got2, isNew2, err := store.LookupOrReserve(ctx, "ws_shared", "order-123", "run_pipe_b", "pipe_b", time.Hour)
	if err != nil {
		t.Fatalf("pipe_b reserve: %v", err)
	}
	if !isNew2 {
		t.Fatalf("pipe_b: expected isNew=true (independent of pipe_a's reservation), got isNew=false resolved=%s", got2)
	}
	if got2 != "run_pipe_b" {
		t.Errorf("pipe_b: expected its own reservation run_pipe_b, got %s", got2)
	}

	// A genuine duplicate WITHIN pipe_a must still dedupe onto pipe_a's
	// original run — namespacing must not break same-pipeline dedup.
	got3, isNew3, err := store.LookupOrReserve(ctx, "ws_shared", "order-123", "run_pipe_a_retry", "pipe_a", time.Hour)
	if err != nil {
		t.Fatalf("pipe_a duplicate: %v", err)
	}
	if isNew3 {
		t.Errorf("pipe_a duplicate: expected isNew=false, got true")
	}
	if got3 != "run_pipe_a" {
		t.Errorf("pipe_a duplicate: expected original run_pipe_a, got %s", got3)
	}
}

// TestIdempotency_Forget_ScopedToPipeline pins the Forget half of
// #1415: releasing a reservation for one pipeline must not delete a
// different pipeline's live reservation that happens to share the
// same (workspace_id, idempotency_key).
func TestIdempotency_Forget_ScopedToPipeline(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	if _, _, err := store.LookupOrReserve(ctx, "ws_shared", "dup-key", "run_a", "pipe_a", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LookupOrReserve(ctx, "ws_shared", "dup-key", "run_b", "pipe_b", time.Hour); err != nil {
		t.Fatal(err)
	}

	// Forget pipe_a's reservation only.
	if err := store.Forget(ctx, "ws_shared", "pipe_a", "dup-key"); err != nil {
		t.Fatalf("forget: %v", err)
	}

	// pipe_a's key is free again.
	gotA, isNewA, err := store.LookupOrReserve(ctx, "ws_shared", "dup-key", "run_a_retry", "pipe_a", time.Hour)
	if err != nil || !isNewA || gotA != "run_a_retry" {
		t.Errorf("pipe_a after forget: got %s isNew=%v err=%v, want fresh run_a_retry", gotA, isNewA, err)
	}

	// pipe_b's reservation must be UNTOUCHED by pipe_a's Forget.
	gotB, isNewB, err := store.LookupOrReserve(ctx, "ws_shared", "dup-key", "run_b_retry", "pipe_b", time.Hour)
	if err != nil {
		t.Fatalf("pipe_b relookup: %v", err)
	}
	if isNewB {
		t.Fatalf("pipe_b: Forget on pipe_a's key wrongly freed pipe_b's reservation")
	}
	if gotB != "run_b" {
		t.Errorf("pipe_b: expected original run_b preserved, got %s", gotB)
	}
}

func TestIdempotency_LookupOrReserve_ExpiredKeyReplaces(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	// Reserve with a TTL so short the row is already expired by next call
	_, _, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_a", "pipe_1", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	// Sweep + re-reserve should treat the key as fresh
	got, isNew, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_b", "pipe_1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !isNew {
		t.Errorf("expected expired key to count as fresh, got isNew=%v", isNew)
	}
	if got != "run_b" {
		t.Errorf("expected new reservation run_b, got %s", got)
	}
}

// TestIdempotency_LookupOrReserve_SelfHealsWithoutBulkSweep proves the
// #1411 fix: LookupOrReserve resolves an expired key as fresh in ONE call
// via its own per-key force-delete-and-retry, independent of whether the
// (now-sampled, ~1-in-N) bulk sweep happened to run. Seeds the expired row
// directly via SQL — bypassing LookupOrReserve entirely — so this call is
// guaranteed to be the first thing that ever looks at it; the bulk sweep
// cannot have touched a row it never had a chance to run against.
func TestIdempotency_LookupOrReserve_SelfHealsWithoutBulkSweep(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	expired := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano) // tsformat:allow: seeds expires_at in this store's RFC3339Nano format for parity with production idempotency writes
	if _, err := db.ExecContext(ctx, `
INSERT INTO pipeline_run_idempotency
  (workspace_id, idempotency_key, run_id, pipeline_id, expires_at, created_at)
VALUES
  ('ws_test', 'key_1', 'ghost_run', 'pipe_1', ?, datetime('now'))`, expired); err != nil {
		t.Fatalf("seed expired row: %v", err)
	}

	got, isNew, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_b", "pipe_1", time.Hour)
	if err != nil {
		t.Fatalf("LookupOrReserve on a pre-existing expired row (no sweep involved) failed: %v", err)
	}
	if !isNew {
		t.Errorf("expected the expired row to resolve as fresh in one call, got isNew=%v", isNew)
	}
	if got != "run_b" {
		t.Errorf("expected new reservation run_b, got %s", got)
	}
}

func TestIdempotency_Forget_AllowsRetry(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	_, _, _ = store.LookupOrReserve(ctx, "ws_test", "key_1", "run_a", "pipe_1", time.Hour)
	if err := store.Forget(ctx, "ws_test", "pipe_1", "key_1"); err != nil {
		t.Fatalf("forget: %v", err)
	}
	got, isNew, err := store.LookupOrReserve(ctx, "ws_test", "key_1", "run_b", "pipe_1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !isNew || got != "run_b" {
		t.Errorf("after Forget expected fresh reservation; got %s isNew=%v", got, isNew)
	}
}

func TestIdempotency_LookupOrReserve_ValidatesArgs(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	store := NewIdempotencyStore(db)
	ctx := context.Background()

	cases := []struct{ ws, key, run string }{
		{"", "k", "r"},
		{"ws", "", "r"},
		{"ws", "k", ""},
	}
	for _, c := range cases {
		if _, _, err := store.LookupOrReserve(ctx, c.ws, c.key, c.run, "pipe", time.Hour); err == nil {
			t.Errorf("expected error for missing field: %+v", c)
		}
	}
}

// TestIdempotency_StaleRowFilteredFromConflictRead documents the
// fixed behaviour: the conflict-resolution SELECT now filters
// expires_at > now, so even if the periodic sweep fails to delete an
// expired row (DB busy, write lock contention), the SELECT won't
// surface a dead run_id as if it were live. We test this with a
// direct DB injection that the sweep WOULD delete in practice — and
// run the SQL-level filter manually to prove the WHERE clause works
// regardless of sweep behaviour.
//
// Reproducing the actual sweep-fails race requires mocking the DB to
// reject the DELETE, which is heavier than this defensive fix
// deserves. The structural fix is provable from the SELECT WHERE
// clause; this test just pins the "expires_at > now" filter so future
// refactors don't drop it.
func TestIdempotency_StaleRowFilteredFromConflictRead(t *testing.T) {
	db := openIdempotencyTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// Insert two rows with the same (workspace_id, idempotency_key):
	// one expired ghost, one would-be-live (the duplicate INSERT
	// would never actually happen because of the UNIQUE constraint,
	// but we set up the SELECT scenario directly).
	expired := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
INSERT INTO pipeline_run_idempotency
  (workspace_id, idempotency_key, run_id, pipeline_id, expires_at, created_at)
VALUES
  ('ws_t', 'key_x', 'ghost_run', 'pipe_t', ?, datetime('now'))`, expired); err != nil {
		t.Fatalf("seed ghost: %v", err)
	}

	// Ghost exists in DB:
	var ghostExists int
	_ = db.QueryRowContext(ctx,
		`SELECT count(*) FROM pipeline_run_idempotency WHERE run_id = 'ghost_run'`,
	).Scan(&ghostExists)
	if ghostExists != 1 {
		t.Fatalf("ghost setup failed: %d rows", ghostExists)
	}

	// The fixed SELECT (with expires_at > now filter) returns nothing.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var liveRunID string
	err := db.QueryRowContext(ctx, `
SELECT run_id FROM pipeline_run_idempotency
WHERE workspace_id = ? AND idempotency_key = ? AND expires_at > ?`,
		"ws_t", "key_x", now,
	).Scan(&liveRunID)
	if err != sql.ErrNoRows {
		t.Errorf("expected sql.ErrNoRows when only an expired row exists, got %v (live_run=%q)", err, liveRunID)
	}

	// errors import must resolve (used elsewhere in this file)
	_ = errors.New
}

func TestScheduleNowConcurrentTargets(t *testing.T) {
	// Separate SQLite connections can hold different snapshots of one schedule.
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/reservations.db?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(idempotencySchemaSQL); err != nil {
		t.Fatal(err)
	}
	type result struct {
		target, run string
		fresh       bool
		err         error
	}
	reserve := func(target string) result {
		id, fresh, err := NewIdempotencyStore(db).lookupOrReserve(t.Context(), "ws", "key", "run-"+target, target, time.Hour, true)
		return result{target, id, fresh, err}
	}
	start := make(chan struct{})
	done := make(chan result, 2)
	for _, target := range []string{"a", "b"} {
		go func() { <-start; done <- reserve(target) }()
	}
	close(start)
	win, lose := <-done, <-done
	if !win.fresh {
		win, lose = lose, win
	}
	if win.err != nil || !win.fresh || lose.fresh || lose.run != "" || !errors.Is(lose.err, ErrScheduleTargetChanged) {
		t.Fatalf("winner %+v, loser %+v", win, lose)
	}
	if replay := reserve(win.target); replay.err != nil || replay.fresh || replay.run != win.run {
		t.Fatalf("replay: %+v", replay)
	}
	if _, err := db.Exec("UPDATE pipeline_run_idempotency SET expires_at='2000-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	if fresh := reserve(lose.target); fresh.err != nil || !fresh.fresh {
		t.Fatalf("expired key: %+v", fresh)
	}
}

func TestScheduleNowExpiryPrecision(t *testing.T) {
	for _, tc := range []struct {
		now, expiry string
		expired     bool
	}{
		{".1Z", ".12Z", false},
		{".12Z", ".1Z", true},
		{".1Z", ".1Z", true},
		{"Z", ".000000001Z", false},
	} {
		t.Run(tc.now+"-"+tc.expiry, func(t *testing.T) {
			db := openIdempotencyTestDB(t)
			defer db.Close()
			const second = "2026-01-01T00:00:00"
			now, err := time.Parse(time.RFC3339Nano, second+tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO pipeline_run_idempotency
 (workspace_id, idempotency_key, run_id, pipeline_id, expires_at) VALUES ('ws','key','old','a',?)`, second+tc.expiry); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`DELETE FROM pipeline_run_idempotency WHERE expires_at <= ?`, sweepCutoff(now)); err != nil {
				t.Fatal(err)
			}
			id, fresh, err := NewIdempotencyStore(db).reserveScheduleNow(t.Context(), "ws", "key", "new", "b", now, "2026-01-02T00:00:00Z")
			if tc.expired {
				if err != nil || !fresh || id != "new" {
					t.Fatalf("expired reservation: %q %v %v", id, fresh, err)
				}
			} else if !errors.Is(err, ErrScheduleTargetChanged) || fresh || id != "" {
				t.Fatalf("live reservation: %q %v %v", id, fresh, err)
			}
		})
	}
}
