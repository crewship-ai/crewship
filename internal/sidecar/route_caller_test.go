package sidecar

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// crewTokenRoutes are the routes that act with the crew's own token. Each says
// what the caller may reach and where that is decided. A route that is not
// here fails TestCrewTokenRoutesAreDecided.
var crewTokenRoutes = map[string]struct {
	path   string // a request the router accepts
	target string // who may reach what, decided by the server
	crew   bool   // the whole crew may do it
}{
	"GET /results/":               {"/results/a1", "the audience of the work's source", false},
	"GET /mission/":               {"/mission/m1", "the crew's mission; its text and results by their source", false},
	"GET /standup":                {"/standup", "text open to the whole workspace, own crew", true},
	"GET /connections":            {"/connections", "the crew's own links", true},
	"GET /crew-connections":       {"/crew-connections", "the crew's own links", true},
	"GET /connections/ /messages": {"/connections/peer/messages", "messages the crew sent or received", true},
	"GET /connections/ /files":    {"/connections/peer/files", "an active link in the right direction", true},
	"POST /connections/ /files":   {"/connections/peer/files", "an active link that allows delivery", true},
	"GET /crews":                  {"/crews", "names of the own and linked crews", true},
	"GET /crews/telemetry":        {"/crews/telemetry", "containers of the own crew, also for a script without an agent", true},
	"GET /credentials":            {"/credentials", "credentials assigned to the calling agent", false},
	"POST /crew/create":           {"/crew/create", "the crew's autonomy level", true},
	"POST /agent/create":          {"/agent/create", "the crew's autonomy level", true},
	"POST /spawn":                 {"/spawn", "the autonomy level of both crews and a link between them", true},
	"POST /skills/author":         {"/skills/author", "the crew's autonomy level", true},
	"POST /skills/generate":       {"/skills/generate", "the crew's autonomy level", true},
	"POST /credentials/create":    {"/credentials/create", "a signed person only", false},
	"POST /credentials/ /rotate":  {"/credentials/c1/rotate", "a signed person only", false},
	"GET /pipelines":              {"/pipelines", "a signed-in person only; agents use list_routines", false},
	"GET /pipelines/":             {"/pipelines/r1", "a signed-in person only", false},
	"POST /pipelines/ /dry_run":   {"/pipelines/r1/dry_run", "a signed-in person only", false},
	"GET /manifest":               {"/manifest", "the container's own manifest", true},
	"PATCH /manifest":             {"/manifest", "the container's own manifest", true},
}

func TestCrewTokenRoutesAreDecided(t *testing.T) {
	bodies := packageHandlerBodies(t)
	seen := map[string]bool{}
	for _, rt := range routeKeysFromSource(t) {
		body := bodies[rt.handler]
		if !strings.Contains(body, "routeCaller(w, r)") {
			continue
		}
		seen[rt.key] = true
		if d, ok := crewTokenRoutes[rt.key]; !ok || d.target == "" {
			t.Errorf("route %q acts with the crew's token but crewTokenRoutes does not say what its caller may reach", rt.key)
		}
	}
	for key := range crewTokenRoutes {
		if !seen[key] {
			t.Errorf("crewTokenRoutes names %q, which no handler guards with routeCaller", key)
		}
	}
	// Nothing else may stay without a decision about the caller.
	open := map[string]bool{
		"GET /mission/templates": true, // a fixed list
		"GET /.well-known/":      true, // always 404
		"POST /page-webhooks/":   true, // carries its own token for one panel
	}
	for key, kind := range sidecarRouteGuards {
		if kind == guardNone && !open[key] {
			t.Errorf("route %q has no decision about its caller", key)
		}
	}
}

func crewTokenRouteServer(t *testing.T, provisioned bool) (h http.Handler, token string, proofs *[]string) {
	t.Helper()
	proofs = &[]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/internal/runs/") {
			_, _ = io.WriteString(w, `{"current":true,"live":true}`)
			return
		}
		*proofs = append(*proofs, r.Header.Get("X-Crewship-Run-Token"))
		if r.URL.Path == "/api/v1/internal/crews" && r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[{"id":"crew-2","slug":"peer"}]`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	ipc := &IPCConfig{BaseURL: upstream.URL, Token: "crew-token", AgentID: "agent-1", AgentSlug: "alpha", CrewID: "crew-1", WorkspaceID: "ws-1"}
	if provisioned {
		ipc.AgentToken = "boot-agent-token-0123456789"
		ipc.AgentRunKey = internaltoken.DeriveAgentRunKey("master", "ws-1", "crew-1")
		token = internaltoken.DeriveAgentRunToken(ipc.AgentRunKey, "ws-1", "agent-2", "run-2")
	}
	s := NewServer(ServerConfig{IPC: ipc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if provisioned {
		s.runs.start("run-2", runState{AgentID: "agent-2", AgentSlug: "beta"})
	}
	return s.buildHandler(nil), token, proofs
}

func TestCrewTokenRoutesRefuseAnUnknownCaller(t *testing.T) {
	h, token, proofs := crewTokenRouteServer(t, true)
	foreign := internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey("master", "ws-1", "crew-2"), "ws-1", "agent-9", "run-9")
	for key, d := range crewTokenRoutes {
		method, _, _ := strings.Cut(key, " ")
		for name, tok := range map[string]string{"no token": "", "a made-up token": "nonsense", "a token of another crew": foreign} {
			want := http.StatusForbidden
			if key == "GET /crews/telemetry" && tok == "" {
				want = http.StatusOK
			}
			*proofs = nil
			req := loopbackRequest(method, d.path, strings.NewReader(`{}`))
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != want {
				t.Errorf("%s with %s: %d, want %d", key, name, w.Code, want)
			}
			if want == http.StatusForbidden && len(*proofs) != 0 {
				t.Errorf("%s with %s still reached the server", key, name)
			}
		}
		// The caller's own token is let through, and the server gets it.
		if strings.HasSuffix(key, "/manifest") {
			continue
		}
		*proofs = nil
		req := loopbackRequest(method, d.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code == http.StatusForbidden {
			t.Errorf("%s refused its own agent: %s", key, w.Body.String())
		}
		for _, proof := range *proofs {
			if proof != token {
				t.Errorf("%s asked the server without the caller's run token", key)
			}
		}
	}
}

// A sidecar without agent tokens cannot name a caller. It says so to the
// server by sending no proof, and does not borrow the agent it started with.
func TestCrewTokenRoutesWithoutAgentTokensNameNobody(t *testing.T) {
	h, _, proofs := crewTokenRouteServer(t, false)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, loopbackRequest(http.MethodGet, "/results/a1", nil))
	if w.Code != http.StatusOK || len(*proofs) != 1 || (*proofs)[0] != "" {
		t.Fatalf("status %d, proofs %q; want the request passed on without a caller", w.Code, *proofs)
	}
}
