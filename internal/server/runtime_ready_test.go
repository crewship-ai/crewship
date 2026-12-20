package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

type readyContainer struct {
	mockContainer
	err error
}

func (m readyContainer) RuntimeReady(context.Context) error { return m.err }

func TestReadyzReportsRuntimeWithoutBreakingLiveness(t *testing.T) {
	for _, tc := range []struct {
		name        string
		container   func() *Server
		wantStatus  int
		wantRuntime string // "" = the key must be absent
	}{
		{"runtime ready", func() *Server { return &Server{container: &readyContainer{}} }, 200, "ok"},
		{"daemon cannot see the runtime files", func() *Server {
			return &Server{container: &readyContainer{err: errors.New("/secret/path must not appear")}}
		}, 503, "unavailable"},
		{"provider without a readiness opinion", func() *Server { return &Server{container: &mockContainer{}} }, 200, ""},
		{"no container provider (--no-docker)", func() *Server { return &Server{} }, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.container()
			ready := httptest.NewRecorder()
			s.handleReadyz(ready, httptest.NewRequest("GET", "/readyz", nil))
			if ready.Code != tc.wantStatus {
				t.Fatalf("readyz=%d: %s", ready.Code, ready.Body.String())
			}
			if strings.Contains(ready.Body.String(), "/secret/path") {
				t.Fatalf("readyz leaks the reason: %s", ready.Body.String())
			}
			var body struct {
				Checks map[string]string `json:"checks"`
			}
			if err := json.Unmarshal(ready.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got := body.Checks["runtime"]; got != tc.wantRuntime {
				t.Fatalf("checks.runtime=%q, want %q", got, tc.wantRuntime)
			}
			live := httptest.NewRecorder()
			s.handleHealthz(live, httptest.NewRequest("GET", "/healthz", nil))
			if live.Code != 200 {
				t.Fatalf("an unready runtime failed liveness: %d", live.Code)
			}
		})
	}
}

// #5420: managed IPC requested but not served is a warning, not unreadiness;
// the server serves everything it did before. The reason stays in the log.
func TestReadyzReportsDisabledManagedIPC(t *testing.T) {
	s := &Server{managedIPCWarning: "inspect crewship-agents: 403 at /secret/path"}
	ready := httptest.NewRecorder()
	s.handleReadyz(ready, httptest.NewRequest("GET", "/readyz", nil))
	if ready.Code != 200 {
		t.Fatalf("readyz=%d: %s", ready.Code, ready.Body.String())
	}
	if !strings.Contains(ready.Body.String(), `"managed_ipc":"disabled"`) || strings.Contains(ready.Body.String(), "/secret/path") {
		t.Fatalf("readyz body %s", ready.Body.String())
	}
	clean := httptest.NewRecorder()
	(&Server{}).handleReadyz(clean, httptest.NewRequest("GET", "/readyz", nil))
	if strings.Contains(clean.Body.String(), "warnings") {
		t.Fatalf("warning without a cause: %s", clean.Body.String())
	}
}

// #5420: a workspace whose audit chain refuses appends is a warning naming
// the OWNER step, not unreadiness.
func TestReadyzReportsAuditResealRequired(t *testing.T) {
	pending := 1
	s := &Server{auditResealPending: func() int { return pending }}
	ready := httptest.NewRecorder()
	s.handleReadyz(ready, httptest.NewRequest("GET", "/readyz", nil))
	if ready.Code != 200 || !strings.Contains(ready.Body.String(), `"audit":"reseal_required"`) {
		t.Fatalf("readyz=%d %s", ready.Code, ready.Body.String())
	}
	pending = 0
	clean := httptest.NewRecorder()
	s.handleReadyz(clean, httptest.NewRequest("GET", "/readyz", nil))
	if strings.Contains(clean.Body.String(), "warnings") {
		t.Fatalf("warning after reseal: %s", clean.Body.String())
	}
}

// Both warnings are reported together.
func TestReadyzReportsBothWarnings(t *testing.T) {
	s := &Server{managedIPCWarning: "x", auditResealPending: func() int { return 2 }}
	ready := httptest.NewRecorder()
	s.handleReadyz(ready, httptest.NewRequest("GET", "/readyz", nil))
	if body := ready.Body.String(); !strings.Contains(body, `"managed_ipc":"disabled"`) || !strings.Contains(body, `"audit":"reseal_required"`) {
		t.Fatalf("readyz body %s", body)
	}
}
