package docker_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Exec is synthetic. ExecInspect is the production provider method.
type cleanupProbe struct {
	*docker.Provider
	starts int
}

func (p *cleanupProbe) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	p.starts++
	if cfg.ContainerID != "fixture" || cfg.User != "1001:1001" {
		return nil, fmt.Errorf("unexpected cleanup target")
	}
	return &provider.ExecResult{ExecID: fmt.Sprintf("probe-%d", p.starts)}, nil
}

func TestCleanupInspectAcrossReopen(t *testing.T) {
	replies := []string{
		`{"Running":false}`,
		`{"Running":false,"ExitCode":null}`,
		`{"Running":false,"ExitCode":7}`,
		`{"Running":false,"ExitCode":0}`,
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n > len(replies) || r.Method != "GET" || r.URL.Path != fmt.Sprintf("/v1.43/exec/probe-%d/json", n) {
			t.Errorf("unexpected inspect %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, replies[n-1])
	}))
	t.Cleanup(srv.Close)
	probe := &cleanupProbe{Provider: docker.NewCleanupInspectorForTest(t, "tcp://"+srv.Listener.Addr().String())}
	db := testutil.MigratedSQLDB(t)
	var path string
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil || path == "" {
		t.Fatalf("database path: %v", err)
	}
	const files = `{"targets":[{"agent_slug":"writer","crew_id":"%s","crew_slug":"crew","env_var":"TEST_SLOT","cred_type":"SECRET"}]}`
	for _, crew := range []string{"target", "other"} {
		if _, err := db.Exec("INSERT INTO credential_file_cleanups (id,credential_id,crew_id,workspace_id,files,created_at) VALUES (?, 'shared', ?, 'ws', ?, '2026-01-01T00:00:00Z')", crew, crew, fmt.Sprintf(files, crew)); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	for i, step := range []string{"missing", "null", "nonzero", "zero", "repeat"} {
		gateErr := api.CrewCredentialRemovalGate(db, probe, slog.Default())(t.Context(), "target", "fixture")
		pending := i < 3
		wantCalls := min(i+1, len(replies))
		var err error
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow("SELECT count(*) FROM credential_file_cleanups").Scan(&count); err != nil {
			t.Fatal(err)
		}
		wantRows := 1
		if pending {
			wantRows++
		}
		t.Logf("%s: gate=%v starts=%d inspect=%d reopened rows=%d", step, gateErr, probe.starts, calls.Load(), count)
		if count != wantRows || (gateErr != nil) != pending || probe.starts != wantCalls || int(calls.Load()) != wantCalls {
			t.Fatalf("%s: rows=%d", step, count)
		}
		for _, crew := range []string{"target", "other"} {
			if crew == "target" && !pending {
				continue
			}
			var raw string
			if err := db.QueryRow("SELECT files FROM credential_file_cleanups WHERE id=? AND crew_id=? AND workspace_id='ws' AND credential_id='shared' AND created_at='2026-01-01T00:00:00Z'", crew, crew).Scan(&raw); err != nil || raw != fmt.Sprintf(files, crew) {
				t.Fatalf("%s: changed %s row: %v", step, crew, err)
			}
		}
	}
}
