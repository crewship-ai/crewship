package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/memory"
)

// Every way of taking a credential away is visible to the crew's sidecar on its
// next request: the listing its reaper reads and the per-agent grants.
func TestCrewBoundary_WithdrawnCredentialDisappears(t *testing.T) {
	for _, tc := range []struct {
		name, setup    string
		listed, grants bool
	}{
		{"still granted", ``, true, true},
		{"revoked", `UPDATE credentials SET status = 'REVOKED' WHERE id = 'credential-b'`, false, false},
		{"deleted", `UPDATE credentials SET deleted_at = datetime('now') WHERE id = 'credential-b'`, false, false},
		{"lease lapsed", `UPDATE agent_credentials SET expires_at = '2020-01-01T00:00:00Z' WHERE credential_id = 'credential-b'`, false, false},
		{"unassigned", `DELETE FROM agent_credentials WHERE credential_id = 'credential-b'`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newCrewBoundaryRig(t)
			for _, q := range []string{`DELETE FROM credential_crews WHERE credential_id = 'credential-b'`,
				`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('grant-b', 'agent-b', 'credential-b', 'ANTHROPIC_API_KEY', 0)`, tc.setup} {
				if q == "" {
					continue
				}
				if _, err := rig.db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			list := rig.call("crew-b", http.MethodGet, "/api/v1/internal/credentials", "")
			if got := strings.Contains(list.Body.String(), "credential-b"); list.Code != 200 || got != tc.listed {
				t.Errorf("listed = %v, want %v: %d %s", got, tc.listed, list.Code, fenceTrim(list.Body.String()))
			}
			grants := rig.call("crew-b", http.MethodGet, "/api/v1/internal/credential-grants?crew_id=crew-b", "")
			if got := strings.Contains(grants.Body.String(), "credential-b"); grants.Code != 200 || got != tc.grants {
				t.Errorf("granted = %v, want %v: %d %s", got, tc.grants, grants.Code, fenceTrim(grants.Body.String()))
			}
			for _, path := range []string{"/credentials", "/credential-grants"} {
				if rr := rig.call("crew-a", http.MethodGet, "/api/v1/internal"+path, ""); strings.Contains(rr.Body.String(), "credential-b") {
					t.Errorf("sibling crew sees the credential on %s: %s", path, fenceTrim(rr.Body.String()))
				}
			}
		})
	}
}

// Memory files live on the host next to each other; the acting agent decides
// which crew's tree is read, and it has to be an agent of the token's crew.
func TestCrewBoundary_MemoryFilesStayInsideTheCrew(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	base := t.TempDir()
	router, err := NewRouter(rig.db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
		WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)), WithStoragePath(base))
	if err != nil {
		t.Fatal(err)
	}
	agentRoot, err := memory.HostAgentMemoryRoot(base, "crew-b", "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	crewRoot, err := memory.HostCrewMemoryRoot(base, "crew-b")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(agentRoot, "AGENT.md"), filepath.Join(crewRoot, "CREW.md")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(crewBoundaryMarker+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(crew, slug, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/memory/canonical?"+query, nil)
		req.RemoteAddr = "172.18.0.5:40000"
		req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, crew))
		req.Header.Set("X-Acting-Agent-Slug", slug)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}
	for _, q := range []string{"scope=agent&file=AGENT.md", "scope=crew&file=CREW.md"} {
		if rr := read("crew-b", "agent-b", q); rr.Code != 200 || !strings.Contains(rr.Body.String(), crewBoundaryMarker) {
			t.Errorf("own memory %s: %d %s", q, rr.Code, fenceTrim(rr.Body.String()))
		}
		for _, slug := range []string{"agent-a", "agent-b"} {
			if rr := read("crew-a", slug, q); strings.Contains(rr.Body.String(), crewBoundaryMarker) {
				t.Errorf("crew A as %s read crew B memory %s: %d", slug, q, rr.Code)
			}
		}
	}
	for _, file := range []string{"../../../crew-b/shared/.memory/CREW.md", "daily/../../../../crew-b/shared/.memory/CREW.md", crewRoot + "/CREW.md"} {
		if rr := read("crew-a", "agent-a", "scope=crew&file="+file); rr.Code < 400 {
			t.Errorf("path %q accepted: %d %s", file, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
}
