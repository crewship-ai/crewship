package server

import (
	"context"
	"errors"
	"testing"
)

func TestNetworkRevocationRetriesAfterFailedStop(t *testing.T) {
	s := newTestServerWithDeps(t)
	ctr := &covSidecarContainer{stopErr: errors.New("runtime unavailable")}
	s.container = ctr
	mustExec(t, s.db, `INSERT INTO workspaces (id,name,slug) VALUES ('w','W','w')`)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,network_policy_revision,network_recycle_required,network_apply_state) VALUES ('c','w','C','c',1,1,'saved')`)
	ctx := context.Background()
	if err := s.revokeCrewNetwork(ctx, "c"); err == nil {
		t.Fatal("expected runtime error")
	}
	check := func(expectedState string, expectedRetry bool) {
		t.Helper()
		var state string
		var retry bool
		if err := s.db.QueryRow(`SELECT network_apply_state,network_recycle_required FROM crews WHERE id='c'`).Scan(&state, &retry); err != nil {
			t.Fatal(err)
		}
		if state != expectedState || retry != expectedRetry {
			t.Fatalf("state=%s retry=%t", state, retry)
		}
	}
	check("apply_failed", true)
	ctr.stopErr = nil
	if err := s.reconcilePendingNetworkPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	check("applied_on_next_start", false)
	ctr.stoppedRuntime = ""
	if err := s.revokeCrewNetwork(ctx, "c"); err != nil || ctr.stoppedRuntime != "" {
		t.Fatalf("duplicate revocation stopped runtime %q: %v", ctr.stoppedRuntime, err)
	}
}
