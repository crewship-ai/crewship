package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// execInspectProvider serves exec inspections from statuses, one per call.
// After the last status it repeats the final one.
func execInspectProvider(t *testing.T, statuses ...map[string]any) (*Provider, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/exec/") || !strings.HasSuffix(r.URL.Path, "/json") {
			w.WriteHeader(http.StatusOK)
			return
		}
		status := statuses[min(calls, len(statuses)-1)]
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	}))
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.43"))
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close(); srv.Close() })
	return &Provider{client: cli, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, &calls
}

func TestWaitExecExitWaitsForRecordedCode(t *testing.T) {
	p, calls := execInspectProvider(t,
		map[string]any{"Running": false, "ExitCode": -1},
		map[string]any{"Running": false, "ExitCode": -1},
		map[string]any{"Running": false, "ExitCode": 17},
	)
	code, running, err := p.waitExecExit(t.Context(), "exec", 20)
	if err != nil || running || code != 17 || *calls != 3 {
		t.Fatalf("got code %d running %v error %v after %d inspections, want 17 after 3", code, running, err, *calls)
	}
}

func TestWaitExecExitReportsAnUnrecordedCode(t *testing.T) {
	p, _ := execInspectProvider(t, map[string]any{"Running": false, "ExitCode": -1})
	code, running, err := p.waitExecExit(t.Context(), "exec", 3)
	if !errors.Is(err, errExecExitUnknown) || running || code != 0 {
		t.Fatalf("got code %d running %v error %v, want errExecExitUnknown", code, running, err)
	}
}

func TestWaitExecExitStillRunningAtCap(t *testing.T) {
	p, _ := execInspectProvider(t, map[string]any{"Running": true, "ExitCode": 0})
	_, running, err := p.waitExecExit(t.Context(), "exec", 3)
	if err != nil || !running {
		t.Fatalf("got running %v error %v, want still running", running, err)
	}
}

func TestWaitExecExitStopsOnCancellation(t *testing.T) {
	p, _ := execInspectProvider(t, map[string]any{"Running": false, "ExitCode": -1})
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, err := p.waitExecExit(ctx, "exec", 1200)
	if err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("waited %v with error %v, want a prompt cancellation error", time.Since(started), err)
	}
}
