//go:build managed_image

package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

// Invoked only inside the disposable crew with its scoped fixture token.
// A missing run returns an authenticated negative verdict, distinct from
// the error a failed TLS handshake or rejected authorization would return.
func TestManagedIPCRunStatus(t *testing.T) {
	if os.Getenv("FIXTURE_RUN_STATUS") != "1" {
		t.Fatal("requires the isolated Docker server fixture")
	}
	var ipc IPCConfig
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 16384)).Decode(&ipc); err != nil {
		t.Fatal(err)
	}
	if ipc.BaseURL != managedipc.Origin || os.Geteuid() != 1002 {
		t.Fatal("unexpected IPC fixture")
	}
	if err := ipc.PrepareManagedIPC(t.Context()); err != nil {
		t.Fatal(err)
	}
	const run = "managed-image-no-such-run"
	for _, authorized := range []bool{false, true} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, managedipc.Origin+"/api/v1/internal/runs/"+run+"/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorized {
			req.Header.Set("X-Internal-Token", ipc.Token)
		}
		resp, err := ipc.client(ipcClient).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if !authorized {
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("unscoped status %d, want 403", resp.StatusCode)
			}
			continue
		}
		var answer struct {
			Run    string `json:"run_id"`
			Active *bool  `json:"active"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || answer.Run != run || answer.Active == nil || *answer.Active {
			t.Fatalf("missing explicit inactive verdict for fixture run, status %d", resp.StatusCode)
		}
	}
	t.Setenv(runAuthorityEnv, "1")
	a := newHostRunAuthority(&ipc, nil)
	if a == nil {
		t.Fatal("no scoped authority")
	}
	active, err := a.runIsActive(t.Context(), run)
	if err != nil || active {
		t.Fatalf("expected authenticated inactive verdict, active=%t err=%v", active, err)
	}
}
