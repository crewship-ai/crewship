package api

// DELETE /api/v1/agents/{agentId}/memory/entries (Chat v5 P8), end to end
// against a migrated database and a temporary host tree.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	for i, text := range texts {
		if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": scope + "-seed-" + string(rune('a'+i)), "text": text, "scope": scope}); status != http.StatusCreated {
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
