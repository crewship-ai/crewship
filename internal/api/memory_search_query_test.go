package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/journal"
)

// The whole workspace reads the journal, so a memory search is recorded without
// its words, and an entry that still holds them is for owners and admins.
func TestMemorySearchKeepsItsQueryOutOfTheJournal(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	seedCrewRow(t, db, "ms-crew", ws, "Crew", "ms-crew")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ms-agent',?,'ms-crew','Agent','ms-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,severity,actor_type,summary) VALUES('ms-hit',?,'ms-crew','ms-agent','memory.written','info','agent','zebra plan')`, ws)
	execOrFatal(t, db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('ms-cm','ms-crew',?)`, owner)
	em := &opRecordingEmitter{}
	h := NewMemoryHybridSearchHandler(db, newTestLogger())
	h.SetEmbedder(stubHybridEmbedder{})
	h.SetJournal(em)
	h.SetQueryKeySeed("seed")

	person := func(query string) {
		rr := httptest.NewRecorder()
		h.Search(rr, withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"query":"`+query+`","scope":"crew_shared","crew_id":"ms-crew"}`)), owner, ws, "OWNER"))
		if rr.Code != http.StatusOK {
			t.Fatalf("search = %d %s", rr.Code, rr.Body)
		}
	}
	person("zebra")
	person(" Zebra")
	person("zebra plan")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/memory/search/hybrid", strings.NewReader(`{"query":"zebra","scope":"own"}`))
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(hybridTestMaster, ws, "ms-crew"))
	req.Header.Set(actingAgentSlugHeader, "ms-agent")
	rr := httptest.NewRecorder()
	NewInternalHandler(db, hybridTestMaster, newTestLogger()).requireInternal(http.HandlerFunc(h.SearchInternal)).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("agent search = %d %s", rr.Code, rr.Body)
	}

	if len(em.entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(em.entries))
	}
	var keys []string
	for _, e := range em.entries {
		raw, _ := json.Marshal(e)
		if e.Type != journal.EntryMemorySearched || strings.Contains(strings.ToLower(string(raw)), "zebra") {
			t.Errorf("entry repeats the query: %s", raw)
		}
		key, _ := e.Payload["query_key"].(string)
		keys = append(keys, key)
	}
	if keys[0] == "" || keys[0] != keys[1] || keys[0] != keys[3] || keys[0] == keys[2] {
		t.Errorf("query keys = %v", keys)
	}

	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('ms-member','ms@example.com')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('ms-wm',?,'ms-member','MEMBER')`, ws)
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,entry_type,severity,actor_type,summary,payload) VALUES
		('ms-old',?,'memory.searched','info','agent','search','{"query":"zebra"}'),('ms-new',?,'memory.searched','info','agent','search','{"query_key":"k"}')`, ws, ws)
	jh := NewJournalHandler(db, newTestLogger(), noopEmitter{})
	for _, tc := range []struct {
		user, role string
		old        bool
	}{{owner, "OWNER", true}, {"ms-member", "MEMBER", false}} {
		rr := httptest.NewRecorder()
		jh.List(rr, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/journal?entry_type=memory.searched", nil), tc.user, ws, tc.role))
		body := rr.Body.String()
		if strings.Contains(body, "ms-old") != tc.old || !strings.Contains(body, "ms-new") {
			t.Errorf("%s list = %s", tc.role, body)
		}
	}
}
