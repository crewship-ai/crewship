package consolidate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

func ledgerUnitDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openDB(t)
	t.Cleanup(func() { _ = db.Close() })
	applyV89Schema(t, db)
	applyLedgerSchema(t, db)
	return db
}

func countMutations(t *testing.T, db *sql.DB, opID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_mutations WHERE operation_id = ?`, opID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// replaceCard advances the revision with each new write, answers a retry of
// the same operation as idempotent without a new revision, and overrides an
// out-of-contract edit (the card is a derived summary).
func TestReplaceCard_RevisionAdvancesAndRetryIsIdempotent(t *testing.T) {
	db := ledgerUnitDB(t)
	base := t.TempDir()
	ledger := cardLedger{DB: db, BlobRoot: filepath.Join(base, "versions")}
	path := filepath.Join(base, "peers", "u.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const audit = "agent:dev/peers/u.md"
	write := func(op, content string) memory.MutateResult {
		t.Helper()
		res, err := replaceCard(context.Background(), ledger, cardWrite{
			WorkspaceID: "ws_test", OperationID: op, Source: "peer_card_sweep",
			Scope: "agent:dev", Path: path, AuditPath: audit, Content: content,
		})
		if err != nil {
			t.Fatalf("replaceCard %s: %v", op, err)
		}
		return res
	}

	first := write("card-1", "first card\n")
	if first.Revision != 1 || first.Idempotent {
		t.Fatalf("first = rev %d idempotent %v", first.Revision, first.Idempotent)
	}
	retry := write("card-1", "first card\n")
	if !retry.Idempotent || retry.Revision != 1 || anchorRevision(t, db, "ws_test", audit) != 1 {
		t.Fatalf("retry = rev %d idempotent %v, anchor %d", retry.Revision, retry.Idempotent, anchorRevision(t, db, "ws_test", audit))
	}
	if n := countMutations(t, db, "card-1"); n != 1 {
		t.Fatalf("retry recorded %d mutations for one operation", n)
	}
	if second := write("card-2", "second card\n"); second.Revision != 2 {
		t.Fatalf("second = rev %d", second.Revision)
	}
	if err := os.WriteFile(path, []byte("erased by a privacy request\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if third := write("card-3", "third card\n"); third.Revision != 3 {
		t.Fatalf("after an outside edit = rev %d, want 3", third.Revision)
	}
	if body, _ := os.ReadFile(path); string(body) != "third card\n" {
		t.Fatalf("card = %q", body)
	}
}

// Without a blob root the card still goes through Mutate but records nothing.
func TestReplaceCard_NoBlobRootWritesWithoutALedger(t *testing.T) {
	db := ledgerUnitDB(t)
	path := filepath.Join(t.TempDir(), "users", "u.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := replaceCard(context.Background(), cardLedger{DB: db}, cardWrite{
		WorkspaceID: "ws_test", OperationID: "no-ledger", Source: "user_model_sweep",
		Scope: "crew:c1", Path: path, AuditPath: "crew:c1/users/u.md", Content: "model\n",
	})
	if err != nil {
		t.Fatalf("replaceCard: %v", err)
	}
	if body, _ := os.ReadFile(path); string(body) != "model\n" {
		t.Fatalf("file = %q (res %+v)", body, res)
	}
	if n := countMutations(t, db, "no-ledger"); n != 0 {
		t.Fatalf("%d ledger rows without a blob root", n)
	}
}

func appendFor(db *sql.DB, dir, path string, ops *[]string, block func(bool) string) learnedAppend {
	return learnedAppend{
		WorkspaceID: "ws_test", CrewID: "crew_test", ActorType: "consolidator", ActorID: "consolidator",
		Source: "consolidator",
		OperationID: func(attempt int) string {
			op := fmt.Sprintf("append-%d-%d", len(*ops), attempt)
			*ops = append(*ops, op)
			return op
		},
		Path: path, BlobRoot: filepath.Join(dir, "versions"), Block: block,
	}
}

// The first block of a missing file carries the header, a later one the
// divider, and each append advances the revision by one.
func TestAppendLearned_HeaderThenDividerAdvanceRevision(t *testing.T) {
	db := ledgerUnitDB(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "learned-2026-12-11.md")
	audit := canonicalAuditPathFor("crew_test", path)
	block := func(exists bool) string {
		if exists {
			return "\n---\n\nmore\n"
		}
		return "# Learned rules\n\nfirst\n"
	}
	var ops []string
	for i := 1; i <= 3; i++ {
		if _, err := appendLearned(context.Background(), db, appendFor(db, dir, path, &ops, block)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if rev := anchorRevision(t, db, "ws_test", audit); rev != int64(i) {
			t.Fatalf("revision after append %d = %d", i, rev)
		}
	}
	body, _ := os.ReadFile(path)
	if strings.Count(string(body), "# Learned rules") != 1 || strings.Count(string(body), "more") != 2 {
		t.Fatalf("learned file:\n%s", body)
	}
}

// Another contract writer that lands between appendLearned's read and its
// Mutate makes the pinned hash stale: the attempt conflicts, the next one
// re-reads under a new operation id and appends onto the other writer's bytes.
// A writer that lands before every attempt exhausts the bound.
func TestAppendLearned_ReReadsAfterAConcurrentWriter(t *testing.T) {
	for _, c := range []struct {
		name       string
		racingFor  int
		wantErr    bool
		wantAppend int
	}{
		{"one race", 1, false, 1},
		{"two races", 2, false, 1},
		{"every attempt raced", learnedAppendAttempts, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := ledgerUnitDB(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "learned-2026-12-11.md")
			blobRoot := filepath.Join(dir, "versions")
			if _, err := memory.Mutate(context.Background(), db, learnedMutate(path, blobRoot, "seed", "# Learned rules\n\nseed\n")); err != nil {
				t.Fatal(err)
			}
			raced := 0
			block := func(bool) string {
				if raced < c.racingFor {
					raced++
					if _, err := memory.Mutate(context.Background(), db, learnedMutate(path, blobRoot, fmt.Sprintf("racer-%d", raced), fmt.Sprintf("racer %d\n", raced))); err != nil {
						t.Fatalf("racer: %v", err)
					}
				}
				return "\n---\n\nmine\n"
			}
			var ops []string
			_, err := appendLearned(context.Background(), db, appendFor(db, dir, path, &ops, block))
			if c.wantErr {
				if !errors.Is(err, memory.ErrMemoryConflict) {
					t.Fatalf("err = %v, want memory_conflict after %d attempts", err, learnedAppendAttempts)
				}
			} else if err != nil {
				t.Fatalf("append: %v", err)
			}
			if len(ops) != min(c.racingFor+1, learnedAppendAttempts) {
				t.Fatalf("operation ids %v", ops)
			}
			seen := map[string]bool{}
			for _, op := range ops {
				if seen[op] {
					t.Fatalf("operation id %s reused across attempts", op)
				}
				seen[op] = true
			}
			body, _ := os.ReadFile(path)
			if got := strings.Count(string(body), "mine"); got != c.wantAppend {
				t.Fatalf("appended %d times:\n%s", got, body)
			}
			for i := 1; i <= c.racingFor; i++ {
				if !strings.Contains(string(body), fmt.Sprintf("racer %d", i)) {
					t.Fatalf("lost racer %d:\n%s", i, body)
				}
			}
			wantRev := int64(1 + c.racingFor + c.wantAppend)
			if rev := anchorRevision(t, db, "ws_test", canonicalAuditPathFor("crew_test", path)); rev != wantRev {
				t.Fatalf("revision = %d, want %d", rev, wantRev)
			}
		})
	}
}

func TestNeedsImport_Table(t *testing.T) {
	for _, c := range []struct {
		name  string
		prior []byte
		want  bool
	}{
		{"missing or empty", nil, false},
		{"canonical LF", []byte("# Learned\n\nrule\n"), false},
		{"CRLF", []byte("# Learned\r\n\r\nrule\r\n"), true},
		{"invalid UTF-8 is copied through", []byte{0xff, 0xfe, '\r', '\n'}, false},
	} {
		if got := needsImport(c.prior); got != c.want {
			t.Errorf("%s: needsImport = %v, want %v", c.name, got, c.want)
		}
	}
}
