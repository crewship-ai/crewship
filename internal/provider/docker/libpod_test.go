package docker

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestEndExecEndsOnlyThisServersRunningExec(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, container string
		running                  bool
		status                   int
		wantCall                 bool
		wantErr                  error
		ok                       bool
	}{
		{name: "running", runtime: "podman", container: "c1", running: true, status: 200, wantCall: true, ok: true},
		{name: "another container", runtime: "podman", container: "c2", running: true, status: 200},
		{name: "already ended", runtime: "podman", container: "c1", status: 200, wantErr: provider.ErrExecNotRunning},
		{name: "podman fails", runtime: "podman", container: "c1", running: true, status: 500, wantCall: true},
		{name: "docker", runtime: "docker", container: "c1", running: true, status: 200, wantErr: errors.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/exec/e1/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{"ID": "e1", "ContainerID": tc.container, "Running": tc.running})
				case strings.HasSuffix(r.URL.Path, "/exec/e1/remove"):
					body, _ := io.ReadAll(r.Body)
					calls = append(calls, r.Method+" "+r.URL.Path+" "+string(body))
					w.WriteHeader(tc.status)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer srv.Close()
			cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			p := &Provider{client: cli, detected: DetectResult{Runtime: tc.runtime, Version: "5.4.2"}}
			err = p.EndExec(t.Context(), "c1", "e1")
			if (err == nil) != tc.ok || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("EndExec = %v", err)
			}
			if (len(calls) == 1) != tc.wantCall || len(calls) > 1 {
				t.Fatalf("calls: %v", calls)
			}
			if tc.wantCall && calls[0] != `POST /v5.4.2/libpod/exec/e1/remove {"Force":true}` {
				t.Fatalf("call: %s", calls[0])
			}
		})
	}
}
