package api

// DELETE /api/v1/agents/{agentId}/memory/entries (Chat v5 P8), end to end
// against a migrated database and a temporary host tree.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

func (f *memMutFixture) crewOnDisk() string {
	f.t.Helper()
	root, err := memory.HostCrewMemoryRoot(f.storage, memMutCrew)
	if err != nil {
		f.t.Fatalf("HostCrewMemoryRoot: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "CREW.md"))
	if err != nil {
		f.t.Fatalf("read CREW.md: %v", err)
	}
	return string(b)
}

// serveEntryRoutes serves both entry routes with the context authedMut builds.
func (f *memMutFixture) serveEntryRoutes(caller memEntryCaller, wsID string) *httptest.Server {
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	mux := http.NewServeMux()
	wrap := func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := withWorkspace(withUser(r.Context(), &AuthUser{ID: caller.userID}), wsID, caller.role)
			next(w, r.WithContext(ctx))
		})
	}
	mux.Handle("POST /api/v1/agents/{agentId}/memory/entries", wrap(h.AddUserEntry))
	mux.Handle("DELETE /api/v1/agents/{agentId}/memory/entries", wrap(h.DeleteUserEntry))
	srv := httptest.NewServer(mux)
	f.t.Cleanup(srv.Close)
	return srv
}

func deleteEntry(t *testing.T, srv *httptest.Server, agentID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/v1/agents/"+agentID+"/memory/entries", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func seedEntries(t *testing.T, srv *httptest.Server, scope string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": scope + "-seed-" + text, "text": text, "scope": scope}); status != http.StatusCreated {
			t.Fatalf("seed %q: %d %v", text, status, out)
		}
	}
}

func TestMemoryEntryDelete_RemovesOneEntryThroughTheLedgerWithAudit(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	seedEntries(t, srv, "agent", "Loan book lives in Finance / Lending.", "Numbers in CZK.")
	before := f.onDisk("AGENT.md")

	status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-1", "entry": "- Loan book lives in Finance / Lending."})
	if status != http.StatusOK || out["entry"] != "Loan book lives in Finance / Lending." || out["file"] != "AGENT.md" || out["idempotent"] != false {
		t.Fatalf("delete: %d %v", status, out)
	}
	after := f.onDisk("AGENT.md")
	if strings.Contains(after, "Loan book") || !strings.Contains(after, "- Numbers in CZK.\n") || len(after) >= len(before) {
		t.Fatalf("AGENT.md after removal = %q", after)
	}

	var op, actorType, source string
	if err := f.db.QueryRow(`SELECT op, actor_type, source FROM memory_mutations WHERE workspace_id = ? ORDER BY new_revision DESC LIMIT 1`, memMutWS).Scan(&op, &actorType, &source); err != nil {
		t.Fatalf("ledger row: %v", err)
	}
	if op != "replace" || actorType != "user" || source != memoryEntryDeleteSource {
		t.Fatalf("ledger row = %q %q %q", op, actorType, source)
	}
	var audits int
	var meta string
	if err := f.db.QueryRow(`SELECT COUNT(*), MAX(metadata) FROM audit_logs WHERE action = ? AND entity_id = ?`, auditActionMemoryEntryRemoved, memMutAgent).Scan(&audits, &meta); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if audits != 1 || strings.Contains(meta, "Loan book") {
		t.Fatalf("audit rows %d, metadata %s", audits, meta)
	}

	// A retry with the same operation id answers with the first removal.
	status, out = deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-1", "entry": "Loan book lives in Finance / Lending."})
	if status != http.StatusOK || out["idempotent"] != true {
		t.Fatalf("retry: %d %v", status, out)
	}
	// A new operation for an entry that is gone is a 404.
	status, out = deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-2", "entry": "Loan book lives in Finance / Lending."})
	if status != http.StatusNotFound || out["code"] != "memory_entry_not_found" {
		t.Fatalf("missing entry: %d %v", status, out)
	}
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = ?`, auditActionMemoryEntryRemoved).Scan(&audits)
	if audits != 1 {
		t.Fatalf("audit rows after retries = %d", audits)
	}
}

func TestMemoryEntryDelete_StaleRevisionIsAConflict(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	seedEntries(t, srv, "agent", "First fact.")
	sum := sha256.Sum256([]byte(f.onDisk("AGENT.md")))
	read := hex.EncodeToString(sum[:])
	// Someone adds an entry after the panel read the file.
	seedEntries(t, srv, "agent", "Second fact.")

	status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-stale", "entry": "First fact.", "expected_sha256": read})
	if status != http.StatusConflict || out["code"] != "memory_conflict" {
		t.Fatalf("stale revision: %d %v", status, out)
	}
	if !strings.Contains(f.onDisk("AGENT.md"), "- First fact.\n") {
		t.Fatal("a conflicting removal changed the file")
	}
	sum = sha256.Sum256([]byte(f.onDisk("AGENT.md")))
	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-fresh", "entry": "First fact.", "expected_sha256": hex.EncodeToString(sum[:])}); status != http.StatusOK {
		t.Fatalf("fresh revision: %d %v", status, out)
	}
}

func TestMemoryEntryDelete_Permissions(t *testing.T) {
	f := newMemMutFixture(t)
	owner := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	seedEntries(t, owner, "agent", "Agent fact.")
	seedEntries(t, owner, "crew", "Crew fact.")
	seedEntryMember(f, "member-plain", "MEMBER", `["chat"]`)
	seedEntryMember(f, "viewer", "VIEWER", `["chat"]`)
	seedEntryMember(f, "writer-out", "MEMBER", `["chat","memory.write"]`)

	for _, c := range []struct {
		caller memEntryCaller
		scope  string
		entry  string
		want   int
	}{
		{memEntryCaller{"member-plain", "MEMBER"}, "agent", "Agent fact.", http.StatusForbidden},
		{memEntryCaller{"viewer", "VIEWER"}, "agent", "Agent fact.", http.StatusForbidden},
		{memEntryCaller{"writer-out", "MEMBER"}, "crew", "Crew fact.", http.StatusForbidden},
		{memEntryCaller{"writer-out", "MEMBER"}, "agent", "Agent fact.", http.StatusOK},
	} {
		srv := f.serveEntryRoutes(c.caller, memMutWS)
		body := map[string]any{"operation_id": "del-" + c.caller.userID + "-" + c.scope, "entry": c.entry, "scope": c.scope}
		if status, out := deleteEntry(t, srv, memMutAgent, body); status != c.want {
			t.Fatalf("%s %s: status %d, want %d (%v)", c.caller.userID, c.scope, status, c.want, out)
		}
	}
	if !strings.Contains(f.crewOnDisk(), "Crew fact.") {
		t.Fatal("a refused crew removal changed CREW.md")
	}
	if status, _ := deleteEntry(t, owner, "agent-missing", map[string]any{"operation_id": "x", "entry": "Agent fact."}); status != http.StatusNotFound {
		t.Fatalf("unknown agent: %d, want 404", status)
	}
}

// An agent may write a line longer than a person may add; it can still be
// removed. Bullets inside a fenced code block are not entries, and "-\t" is.
func TestMemoryEntryDelete_LongLinesFencesAndTabs(t *testing.T) {
	f := newMemMutFixture(t)
	long := strings.Repeat("ž", maxMemoryEntryRunes+200)
	f.mustPost(memMutBody(map[string]any{"operation_id": "agent-long", "content": "- " + long + "\n```\n- Inside a fence\n```\n-\tTabbed fact\n"}))
	srv := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)

	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-long", "entry": long}); status != http.StatusOK {
		t.Fatalf("long entry: %d %v", status, out)
	}
	if strings.Contains(f.onDisk("AGENT.md"), long) {
		t.Fatal("the long entry is still there")
	}
	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-fence", "entry": "Inside a fence"}); status != http.StatusNotFound {
		t.Fatalf("bullet inside a fence: %d %v", status, out)
	}
	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-tab", "entry": "-\tTabbed fact"}); status != http.StatusOK {
		t.Fatalf("tabbed bullet: %d %v", status, out)
	}
	if got := f.onDisk("AGENT.md"); !strings.Contains(got, "```\n- Inside a fence\n```\n") || strings.Contains(got, "Tabbed fact") {
		t.Fatalf("AGENT.md = %q", got)
	}
}

// One operation id removes one entry: reusing it for another entry is a
// conflict, not a replay of the first removal.
func TestMemoryEntryDelete_ReplayComparesTheEntry(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	seedEntries(t, srv, "agent", "First fact.", "Second fact.")
	sum := sha256.Sum256([]byte(f.onDisk("AGENT.md")))
	read := hex.EncodeToString(sum[:])
	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-x", "entry": "First fact.", "expected_sha256": read}); status != http.StatusOK {
		t.Fatalf("first: %d %v", status, out)
	}
	status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-x", "entry": "Second fact."})
	if status != http.StatusConflict || out["code"] != "operation_conflict" {
		t.Fatalf("same id, other entry: %d %v", status, out)
	}
	if !strings.Contains(f.onDisk("AGENT.md"), "- Second fact.\n") {
		t.Fatal("a reused operation id removed a second entry")
	}
	// The retry carries the revision the client read before the first removal.
	if status, out := deleteEntry(t, srv, memMutAgent, map[string]any{"operation_id": "del-x", "entry": "First fact.", "expected_sha256": read}); status != http.StatusOK || out["idempotent"] != true {
		t.Fatalf("same id, same entry: %d %v", status, out)
	}
}

func TestMemoryEntryDelete_RetryRequiresConfirmation(t *testing.T) {
	for _, state := range []string{"intent", "renamed", "conflicted", "drift"} {
		t.Run(state, func(t *testing.T) {
			f := newMemMutFixture(t)
			srv := f.serveEntryRoutes(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
			seedEntries(t, srv, "agent", "Keep me.", "Remove me.")
			before := f.onDisk("AGENT.md")
			body := map[string]any{"entry": "Remove me.", "operation_id": "retry-delete"}
			status, first := deleteEntry(t, srv, memMutAgent, body)
			if status != 200 {
				t.Fatalf("fixture: %d %v", status, first)
			}
			target := f.onDisk("AGENT.md")
			disk := before
			stored := state
			switch state {
			case "renamed":
				disk = target
			case "drift":
				disk += "local edit\n"
				stored = "intent"
			}
			if err := os.WriteFile(f.agentFile("AGENT.md"), []byte(disk), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE memory_mutations SET state=?,confirmed_at=NULL WHERE id=?", stored, first["mutation_id"]); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE memory_revisions SET revision=revision-1,content_sha256=? WHERE last_mutation_id=?", fmt.Sprintf("%x", sha256.Sum256([]byte(before))), first["mutation_id"]); err != nil {
				t.Fatal(err)
			}
			status, out := deleteEntry(t, srv, memMutAgent, body)
			if state == "conflicted" || state == "drift" {
				if status != 409 || out["code"] != "memory_conflict" || f.onDisk("AGENT.md") != disk {
					t.Fatalf("conflict: %d %v", status, out)
				}
				return
			}
			if status != 200 || out["idempotent"] != true || out["mutation_id"] != first["mutation_id"] || f.onDisk("AGENT.md") != target {
				t.Fatalf("retry: %d %v", status, out)
			}
			var actual string
			if err := f.db.QueryRow("SELECT state FROM memory_mutations WHERE id=?", first["mutation_id"]).Scan(&actual); err != nil || actual != "confirmed" {
				t.Fatalf("state=%q err=%v", actual, err)
			}
		})
	}
}
