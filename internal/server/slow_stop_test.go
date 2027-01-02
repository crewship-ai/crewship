package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// slowStopContainer needs longer to stop than the server normally answers in,
// and gives up, like the Docker client, when the request's context ends.
type slowStopContainer struct {
	covSidecarContainer
	takes time.Duration
}

func (c *slowStopContainer) StopCrewRuntime(ctx context.Context, id string) error {
	select {
	case <-time.After(c.takes):
		return c.covSidecarContainer.StopCrewRuntime(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A stop that outlasts the IPC server's deadlines is still answered. It needs a
// real connection: a recorder has no deadlines and passes either way.
func TestContainerStop_AnswersAStopSlowerThanTheServersDeadlines(t *testing.T) {
	for _, action := range []string{"stop", "recycle"} {
		t.Run(action, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			ctr := &slowStopContainer{takes: 900 * time.Millisecond}
			s.container = ctr
			mustExec(t, s.db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws_slow','S','ws-slow')`)
			mustExec(t, s.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew_slow','ws_slow','S','slow')`)
			srv := httptest.NewUnstartedServer(s.ipcMux)
			srv.Config.ReadTimeout = 300 * time.Millisecond
			srv.Config.WriteTimeout = 300 * time.Millisecond
			srv.Start()
			t.Cleanup(srv.Close)

			resp, err := http.Post(srv.URL+"/crews/crew_slow/container/"+action, "", nil)
			if err != nil {
				t.Fatalf("the stop was not answered: %v", err)
			}
			defer resp.Body.Close()
			var body map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.StatusCode != http.StatusOK || body["status"] != "stopped" {
				t.Fatalf("answer = %d %v, want 200 stopped", resp.StatusCode, body)
			}
			if ctr.stoppedRuntime == "" || ctr.stoppedSidecar != "slow" {
				t.Errorf("stopped runtime %q, services %q: the stop ended half way", ctr.stoppedRuntime, ctr.stoppedSidecar)
			}
		})
	}
}
