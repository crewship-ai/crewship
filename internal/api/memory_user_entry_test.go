package api

// POST /api/v1/agents/{agentId}/memory/entries, end to end against a migrated
// SQLite database and a temporary host tree: who may add, what is written and
// where, that it goes through the guaranteed ledger like an agent's write, and
// that it leaves an audit row.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type memEntryCaller struct {
	userID string
	role   string
}

// serveEntries serves the entry route with the context authedMut would build.
func (f *memMutFixture) serveEntries(caller memEntryCaller, wsID string) *httptest.Server {
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/agents/{agentId}/memory/entries", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := withWorkspace(withUser(r.Context(), &AuthUser{ID: caller.userID}), wsID, caller.role)
		h.AddUserEntry(w, r.WithContext(ctx))
	}))
	srv := httptest.NewServer(mux)
	f.t.Cleanup(srv.Close)
	return srv
}

func postEntry(t *testing.T, srv *httptest.Server, agentID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+"/api/v1/agents/"+agentID+"/memory/entries", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func seedEntryMember(f *memMutFixture, id, role, caps string) {
	f.t.Helper()
	execOrFatal(f.t, f.db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, id, id+"@example.test", id)
	execOrFatal(f.t, f.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, capabilities) VALUES (?, ?, ?, ?, ?)`,
		"m-"+id, memMutWS, id, role, caps)
	InvalidateCapabilityCache(memMutWS, id)
}

func TestMemoryEntry_OwnerAddsThroughTheGuaranteedLedgerWithAudit(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)

	status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "ui-1", "text": "  Loan book lives in\nFinance / Lending. "})
	if status != http.StatusCreated {
		t.Fatalf("status %d: %v", status, out)
	}
	if out["entry"] != "Loan book lives in Finance / Lending." || out["file"] != "AGENT.md" || out["scope"] != "agent" {
		t.Fatalf("unexpected body %v", out)
	}
	if num(t, out, "revision") < 1 || out["mutation_id"] == "" {
		t.Fatalf("no ledger revision in %v", out)
	}
	if got := f.onDisk("AGENT.md"); !strings.Contains(got, "- Loan book lives in Finance / Lending.\n") {
		t.Fatalf("AGENT.md = %q", got)
	}

	var actorType, actorID, source string
	if err := f.db.QueryRow(`SELECT actor_type, actor_id, source FROM memory_mutations WHERE workspace_id = ? ORDER BY recorded_at DESC LIMIT 1`, memMutWS).
		Scan(&actorType, &actorID, &source); err != nil {
		t.Fatalf("ledger row: %v", err)
	}
	if actorType != "user" || actorID != "test-user-id" || source != memoryEntrySource {
		t.Fatalf("ledger provenance = %q %q %q", actorType, actorID, source)
	}

	var audits int
	var meta string
	if err := f.db.QueryRow(`SELECT COUNT(*), MAX(metadata) FROM audit_logs WHERE workspace_id = ? AND user_id = ? AND action = ? AND entity_type = 'agent' AND entity_id = ?`,
		memMutWS, "test-user-id", auditActionMemoryEntryAdded, memMutAgent).Scan(&audits, &meta); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if audits != 1 || strings.Contains(meta, "Loan book") {
		t.Fatalf("audit rows %d, metadata %s (the text itself stays out of the audit log)", audits, meta)
	}

	// The same operation id is one entry, not two, and not a second audit row.
	status, out = postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "ui-1", "text": "Loan book lives in Finance / Lending."})
	if status != http.StatusCreated || out["idempotent"] != true {
		t.Fatalf("retry: %d %v", status, out)
	}
	if got := strings.Count(f.onDisk("AGENT.md"), "Loan book"); got != 1 {
		t.Fatalf("entry written %d times", got)
	}
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = ?`, auditActionMemoryEntryAdded).Scan(&audits)
	if audits != 1 {
		t.Fatalf("audit rows after retry = %d", audits)
	}
}

func TestMemoryEntry_CrewScopeWritesCrewMemory(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "ui-c", "text": "Numbers in CZK.", "scope": "crew"})
	if status != http.StatusCreated || out["file"] != "CREW.md" {
		t.Fatalf("crew scope: %d %v", status, out)
	}
}

func TestMemoryEntry_PermissionIsRoleOrMemoryWriteCapability(t *testing.T) {
	f := newMemMutFixture(t)
	seedEntryMember(f, "member-plain", "MEMBER", `["chat"]`)
	seedEntryMember(f, "member-writer", "MEMBER", `["chat","memory.write"]`)
	seedEntryMember(f, "viewer", "VIEWER", `["chat"]`)

	for _, c := range []struct {
		caller memEntryCaller
		want   int
	}{
		{memEntryCaller{"member-plain", "MEMBER"}, http.StatusForbidden},
		{memEntryCaller{"viewer", "VIEWER"}, http.StatusForbidden},
		{memEntryCaller{"member-writer", "MEMBER"}, http.StatusCreated},
	} {
		srv := f.serveEntries(c.caller, memMutWS)
		if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "op-" + c.caller.userID, "text": "Jana owns SME collections."}); status != c.want {
			t.Fatalf("%s: status %d, want %d (%v)", c.caller.userID, status, c.want, out)
		}
	}
}

func TestMemoryEntry_UnknownOrForeignAgentIs404(t *testing.T) {
	f := newMemMutFixture(t)
	execOrFatal(t, f.db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-other', 'Other', 'other')`)
	execOrFatal(t, f.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-other', 'ws-other', 'Other', 'other')`)
	execOrFatal(t, f.db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('agent-foreign', 'ws-other', 'crew-other', 'Foreign', 'foreign')`)
	execOrFatal(t, f.db, `UPDATE agents SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'agent-memmut-beta'`)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	for _, id := range []string{"agent-foreign", "agent-memmut-beta", "agent-missing"} {
		if status, _ := postEntry(t, srv, id, map[string]any{"operation_id": "x", "text": "hello"}); status != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", id, status)
		}
	}
	// A member without the capability still gets 404 for a foreign agent: existence is not confirmed by a 403.
	seedEntryMember(f, "member-plain", "MEMBER", `["chat"]`)
	srv = f.serveEntries(memEntryCaller{"member-plain", "MEMBER"}, memMutWS)
	if status, _ := postEntry(t, srv, "agent-foreign", map[string]any{"operation_id": "x", "text": "hello"}); status != http.StatusNotFound {
		t.Fatalf("foreign agent for a plain member: %d, want 404", status)
	}
}

func TestMemoryEntry_RefusesBadInput(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	for name, body := range map[string]map[string]any{
		"empty":        {"operation_id": "a", "text": "   "},
		"too long":     {"operation_id": "a", "text": strings.Repeat("x", maxMemoryEntryRunes+1)},
		"no operation": {"text": "hello"},
		"bad scope":    {"operation_id": "a", "text": "hello", "scope": "workspace"},
	} {
		if status, out := postEntry(t, srv, memMutAgent, body); status != http.StatusBadRequest {
			t.Fatalf("%s: status %d (%v)", name, status, out)
		}
	}
	raw := `{"operation_id":"a","text":"` + strings.Repeat("y", int(maxMemoryEntryRequestBytes)) + `"}`
	resp, err := http.Post(srv.URL+"/api/v1/agents/"+memMutAgent+"/memory/entries", "application/json", strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", resp.StatusCode)
	}
}

// Live finding 3. 12.: "my password is hunter2" was stored; the scrubber knows
// key formats, not a credential said in words.
func TestMemoryEntry_RefusesACredentialStatedInWords(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "pw", "text": "my password is hunter2"})
	if status != http.StatusUnprocessableEntity || out["rejected"] != true || out["kind"] != "scrubber" {
		t.Fatalf("password phrase: %d %v", status, out)
	}
	if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "ok", "text": "Prefers tables over prose"}); status != http.StatusCreated {
		t.Fatalf("plain entry: %d %v", status, out)
	}
}

// A credential hidden with characters a reader does not see (zero-width
// joiners, soft hyphens, bidi controls) or spelled in compatibility forms
// (full-width letters and colons) is still a credential.
func TestMemoryEntry_RefusesAHiddenCredential(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	for i, text := range []string{
		"my pass​word is hunter2",
		"my pass­word is hunter2",
		"Password： hunter2",
		"ｍｙ ｐａｓｓｗｏｒｄ ｉｓ ｈｕｎｔｅｒ２",
		"The key is AKIA­IOSFODNN7EXAMPLE",
		"The key is AKIAIOSFODNN7⁣EXAMPLE",
	} {
		status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": fmt.Sprintf("hidden-%d", i), "text": text})
		if status != http.StatusUnprocessableEntity || out["rejected"] != true || out["kind"] != "scrubber" {
			t.Errorf("%q: %d %v", text, status, out)
		}
	}
	// Ordinary text that uses those characters on purpose still saves.
	for i, text := range []string{"Signs off with \U0001F469‍\U0001F4BB", "Píše česky, díky za tabulky", "Calls the project ＡＢＣ"} {
		if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": fmt.Sprintf("plain-%d", i), "text": text}); status != http.StatusCreated {
			t.Errorf("%q: %d %v", text, status, out)
		}
	}
}

func TestMemoryEntryStatesCredential(t *testing.T) {
	for _, text := range []string{
		"my password is hunter2", "Password: hunter2", "the PIN is 1234", "pin code = 0000", "API key: sk-live-abc",
		"api_key=abc123", "access token is eyJhbGci", "secret is s3cr3t", "the passcode was 4321", "token: ghp_x",
	} {
		if !memoryEntryStatesCredential(text) {
			t.Errorf("%q: not refused", text)
		}
	}
	for _, text := range []string{
		"Prefers tables over prose", "The token is valid for a day", "Password rotation is monthly", "The secret is to start with the conclusion",
		"Pinned notes live in pins.md", "Ask before sharing a password", "Spin is the CFO's word for it",
	} {
		if memoryEntryStatesCredential(text) {
			t.Errorf("%q: refused", text)
		}
	}
}

func TestMemoryEntry_ScrubberBlocksASecret(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "s", "text": "The key is AKIAIOSFODNN7EXAMPLE"})
	if status != http.StatusUnprocessableEntity || out["rejected"] != true {
		t.Fatalf("secret: %d %v", status, out)
	}
}

// Review of #5732, finding 4: CREW.md reaches every agent of the crew, so a
// crew-scope entry needs membership of that crew (or the workspace manage
// role) on top of memory.write. Agent scope is unchanged.
func TestMemoryEntry_CrewScopeNeedsCrewMembership(t *testing.T) {
	f := newMemMutFixture(t)
	seedEntryMember(f, "manager-out", "MANAGER", `["chat","memory.write"]`)
	seedEntryMember(f, "writer-out", "MEMBER", `["chat","memory.write"]`)
	seedEntryMember(f, "writer-in", "MEMBER", `["chat","memory.write"]`)
	seedEntryMember(f, "admin-out", "ADMIN", `["chat","memory.write"]`)
	execOrFatal(t, f.db, `INSERT INTO crew_members (id, crew_id, user_id, role) VALUES ('cm-writer-in', ?, 'writer-in', 'MEMBER')`, memMutCrew)

	for _, c := range []struct {
		caller memEntryCaller
		scope  string
		want   int
	}{
		{memEntryCaller{"manager-out", "MANAGER"}, "crew", http.StatusForbidden},
		{memEntryCaller{"writer-out", "MEMBER"}, "crew", http.StatusForbidden},
		{memEntryCaller{"writer-out", "MEMBER"}, "agent", http.StatusCreated},
		{memEntryCaller{"manager-out", "MANAGER"}, "agent", http.StatusCreated},
		{memEntryCaller{"writer-in", "MEMBER"}, "crew", http.StatusCreated},
		{memEntryCaller{"admin-out", "ADMIN"}, "crew", http.StatusCreated},
	} {
		srv := f.serveEntries(c.caller, memMutWS)
		body := map[string]any{"operation_id": "op-" + c.caller.userID + "-" + c.scope, "text": "Numbers in CZK.", "scope": c.scope}
		if status, out := postEntry(t, srv, memMutAgent, body); status != c.want {
			t.Fatalf("%s %s: status %d, want %d (%v)", c.caller.userID, c.scope, status, c.want, out)
		}
	}
}

// Each entry a person adds is its own recorded revision of the file, even
// when the entries come back to back: the audit watcher coalesces a burst of
// writes into one version, so the route records the version itself. A retry
// of the same operation records nothing more.
func TestMemoryEntry_EachEntryIsARecordedRevision(t *testing.T) {
	f := newMemMutFixture(t)
	srv := f.serveEntries(memEntryCaller{userID: "test-user-id", role: "OWNER"}, memMutWS)
	texts := []string{"First fact.", "Second fact.", "Third fact."}
	for i, text := range texts {
		if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": fmt.Sprintf("rev-%d", i), "text": text}); status != http.StatusCreated {
			t.Fatalf("entry %d: %d %v", i, status, out)
		}
	}
	if status, out := postEntry(t, srv, memMutAgent, map[string]any{"operation_id": "rev-0", "text": texts[0]}); status != http.StatusCreated || out["idempotent"] != true {
		t.Fatalf("retry: %d %v", status, out)
	}
	path := "agent:" + memMutSlug + "/AGENT.md"
	var versions, writers int
	if err := f.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT sha256) FROM memory_versions WHERE workspace_id = ? AND path = ? AND written_by = 'test-user-id'`,
		memMutWS, path).Scan(&versions, &writers); err != nil {
		t.Fatal(err)
	}
	if versions != len(texts) || writers != len(texts) {
		t.Fatalf("recorded versions = %d (%d distinct), want %d", versions, writers, len(texts))
	}
}
