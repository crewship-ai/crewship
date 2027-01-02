package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// callAs is call with the token of a run, as a current sidecar sends it.
func (rig *crewBoundaryRig) callAs(crew, proof, method, path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "172.18.0.5:40000"
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, crew))
	if proof != "" {
		req.Header.Set("X-Crewship-Run-Token", proof)
	}
	rr := httptest.NewRecorder()
	rig.router.ServeHTTP(rr, req)
	return rr
}

func (rig *crewBoundaryRig) runToken(crew, agent, run string) string {
	return internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(fenceInternalToken, rig.ws, crew), rig.ws, agent, run)
}

func TestCrewWritesNeedANamedAgent(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	router, err := NewRouter(rig.db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
		WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)), WithStoragePath(storageDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	rig.router = router
	execOrFatal(t, rig.db, `UPDATE crews SET autonomy_level='full'`)
	execOrFatal(t, rig.db, `INSERT INTO crew_connections (id, workspace_id, from_crew_id, to_crew_id, direction, status) VALUES ('link', ?, 'crew-b', 'crew-a', 'bidirectional', 'active')`, rig.ws)
	var file bytes.Buffer
	mw := multipart.NewWriter(&file)
	_ = mw.WriteField("requester_crew_id", "crew-b")
	_ = mw.WriteField("path", "report.txt")
	fw, _ := mw.CreateFormFile("file", "report.txt")
	_, _ = fw.Write([]byte("done"))
	_ = mw.Close()

	for _, write := range []struct {
		path, contentType, body string
		status                  int
		action                  string
	}{
		{"/api/v1/internal/crews", "application/json", `{"name":"New","slug":"new-crew"}`, http.StatusCreated, "crew_created"},
		{"/api/v1/internal/agents", "application/json", `{"name":"Extra","slug":"extra","crew_id":"crew-b"}`, http.StatusCreated, "agent_created"},
		{"/api/v1/internal/crew-files/crew-a", mw.FormDataContentType(), file.String(), http.StatusCreated, "file_written"},
		// What is asked for is not valid. The caller is checked before that.
		{"/api/v1/internal/agents/hire", "application/json", `{}`, http.StatusBadRequest, ""},
		{"/api/v1/internal/skills/author?crew_id=crew-b", "application/json", `{}`, http.StatusBadRequest, ""},
		{"/api/v1/internal/skills/generate", "application/json", `{}`, 0, ""},
	} {
		for name, proof := range map[string]string{
			"no agent":                 "",
			"a made-up token":          "agtv2.x.y.z.0",
			"an agent of another crew": rig.runToken("crew-a", "agent-a", "run-a"),
		} {
			rr := rig.callAs("crew-b", proof, http.MethodPost, write.path, write.contentType, write.body)
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "older version") {
				t.Errorf("%s with %s: %d %s", write.path, name, rr.Code, fenceTrim(rr.Body.String()))
			}
		}
		rr := rig.callAs("crew-b", rig.runToken("crew-b", "agent-b", "run-b"), http.MethodPost, write.path, write.contentType, write.body)
		if strings.Contains(rr.Body.String(), "older version") || (write.status != 0 && rr.Code != write.status) {
			t.Errorf("%s refused its own agent: %d %s", write.path, rr.Code, fenceTrim(rr.Body.String()))
		}
		if write.action == "" {
			continue
		}
		var agent string
		if err := rig.db.QueryRow(`SELECT COALESCE(agent_id,'') FROM crew_audit_log WHERE action=? AND from_crew_id='crew-b'`, write.action).Scan(&agent); err != nil || agent != "agent-b" {
			t.Errorf("%s is recorded for %q (%v), want agent-b", write.action, agent, err)
		}
	}
	// A credential takes a person; an agent's token does not replace one.
	for _, path := range []string{"/api/v1/internal/credentials", "/api/v1/internal/credentials/credential-b/rotate"} {
		if rr := rig.callAs("crew-b", rig.runToken("crew-b", "agent-b", "run-b"), http.MethodPost, path, "application/json", `{}`); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s without a person: %d", path, rr.Code)
		}
	}
}

// The reads a crew shares keep working for a sidecar that names no agent. They
// return nothing from anybody's private chat.
func TestSharedCrewReadsWorkWithoutANamedAgent(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	for _, path := range []string{
		"/api/v1/internal/standup?crew_id=crew-b",
		"/api/v1/internal/crew-connections",
		"/api/v1/internal/crew-messages?crew_id=crew-b&direction=all",
		"/api/v1/internal/crews",
		"/api/v1/internal/crews/telemetry",
		"/api/v1/internal/credentials",
	} {
		if rr := rig.call("crew-b", http.MethodGet, path, ""); rr.Code != http.StatusOK {
			t.Errorf("%s: %d %s", path, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	if rr := rig.call("crew-a", http.MethodGet, "/api/v1/internal/crew-files/crew-b?path=.&requester_crew_id=crew-b", ""); rr.Code != http.StatusForbidden {
		t.Errorf("crew A read files as crew B: %d", rr.Code)
	}
}
