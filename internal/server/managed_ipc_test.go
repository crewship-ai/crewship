package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedIPCRoutes(t *testing.T) {
	auth := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Token") != "fixture" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(204)
	})
	tlsHandler, public := managedIPCHandler(auth), managedPublicHandler(auth)
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "/healthz", true},
		{"POST", "/api/v1/internal/assignments", true},
		{"GET", "/api/v1/internal/credentials", true},
		{"POST", "/api/v1/page-webhooks/fixture", true},
		{"GET", "/api/v1/workspaces/ws/pipelines", true},
		{"GET", "/api/v1/workspaces/ws/pipelines/report", true},
		{"POST", "/api/v1/workspaces/ws/pipelines/report/dry_run", true},
		{"POST", "/api/v1/workspaces/ws/pipelines/report", false},
		{"GET", "/api/v1/page-webhooks/fixture", false},
		{"GET", "/api/v1/workspaces/ws/pipelines/report/dry_run", false},
		{"GET", "/api/v1/workspaces/ws/pipelines/a%2fb", false},
		{"GET", "/api/v1/workspaces/ws/credentials", false},
		{"GET", "/crews/id/stats", false},
		{"GET", "/metrics", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			tlsHandler.ServeHTTP(rec, r)
			if tc.allowed && rec.Code != 401 {
				t.Fatal("bypassed handler")
			}
			r.Header.Set("X-Internal-Token", "fixture")
			rec = httptest.NewRecorder()
			tlsHandler.ServeHTTP(rec, r)
			if (rec.Code == 204) != tc.allowed {
				t.Fatal(rec.Code)
			}
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			rec = httptest.NewRecorder()
			public.ServeHTTP(rec, r)
			if rec.Code != 404 {
				t.Fatal("accepted remote plaintext authorization")
			}
			if strings.HasPrefix(tc.path, "/api/v1/internal/") {
				r.RemoteAddr = "127.0.0.1:8080"
				rec = httptest.NewRecorder()
				public.ServeHTTP(rec, r)
				if rec.Code != 204 {
					t.Fatal("blocked server loopback")
				}
			}
		})
	}
}

func TestManagedIPCPortCollisionBeforeRecovery(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := &Server{managedServer: &http.Server{Addr: ln.Addr().String()}}
	if err := s.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "bind managed IPC listener") {
		t.Fatalf("expected early bind refusal, got %v", err)
	}
}
