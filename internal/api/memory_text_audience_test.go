package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

// Everybody sees that an agent keeps notes. What they say, now or earlier, is
// for owners, admins and managers, because it can repeat any conversation.
func TestMemoryTextReaders(t *testing.T) {
	m := newJournalReaders(t)
	base := t.TempDir()
	persona := NewPersonaHandler(m.h.db, newTestLogger(), base, nil)
	crewDir := persona.crewSharedMemoryDir("jr-crew")
	for _, name := range []string{"CREW.md", "pins.md", "learned-orders.md", "daily/2026-12-01.md"} {
		file := filepath.Join(crewDir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(journalMark+" "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	blobs := filepath.Join(base, "versions")
	versions := NewMemoryVersionsHandler(m.h.db, newTestLogger())
	versions.SetBlobRoot(blobs)
	sha := map[string]string{}
	for _, path := range []string{"crew:jr-crew/pins.md", "agent:jr-agent/PERSONA.md"} {
		v, err := memory.RecordVersion(t.Context(), m.h.db, memory.VersionRecord{WorkspaceID: m.ws, Path: path, Tier: memory.TierCrew, Content: []byte(journalMark + " " + path), WrittenBy: "test", BlobRoot: blobs})
		if err != nil {
			t.Fatal(err)
		}
		sha[path] = v.Sha256
	}
	ask := func(user string, serve http.HandlerFunc, url string, values map[string]string) *httptest.ResponseRecorder {
		req := m.request(t.Context(), user, url)
		for k, v := range values {
			req.SetPathValue(k, v)
		}
		rr := httptest.NewRecorder()
		serve(rr, req)
		return rr
	}
	for user, role := range m.roles {
		if user == "outsider" {
			continue
		}
		reads := role == "OWNER" || role == "ADMIN" || role == "MANAGER"
		for _, serve := range []http.HandlerFunc{persona.CrewMemoryInventory, persona.AgentMemoryInventory} {
			rr := ask(user, serve, "/", map[string]string{"crewId": "jr-crew", "agentId": "jr-agent"})
			body := rr.Body.String()
			if rr.Code != http.StatusOK || !strings.Contains(body, "pins.md") || strings.Contains(body, journalMark) != reads || strings.Contains(body, `"state":"restricted"`) == reads || strings.Contains(body, `"revision"`) != reads {
				t.Errorf("%s: %d %s", user, rr.Code, body)
			}
		}
		search := NewMemoryHybridSearchHandler(m.h.db, newTestLogger())
		req := m.request(t.Context(), user, "/")
		req.Method, req.Body = http.MethodPost, io.NopCloser(strings.NewReader(`{"query":"`+journalMark+`"}`))
		rr := httptest.NewRecorder()
		if search.Search(rr, req); (rr.Code == http.StatusForbidden) == reads {
			t.Errorf("%s searches the memory: %d %s", user, rr.Code, rr.Body)
		}
		for path, want := range map[string]bool{"crew:jr-crew/pins.md": reads, "agent:jr-agent/PERSONA.md": true} {
			rr := ask(user, versions.Show, "/?path="+path, map[string]string{"sha": sha[path]})
			if (rr.Code == http.StatusOK) != want || strings.Contains(rr.Body.String(), journalMark) != want {
				t.Errorf("%s opens a version of %s: %d %s", user, path, rr.Code, rr.Body)
			}
			if rr := ask(user, versions.List, "/?path="+path, nil); (rr.Code == http.StatusOK) != want {
				t.Errorf("%s lists the versions of %s: %d", user, path, rr.Code)
			}
		}
	}
}
