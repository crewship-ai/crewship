package server

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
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

type networkRevocationContainer struct {
	covSidecarContainer
	stopping chan [2]string
	stopped  chan struct{}
}

func (c *networkRevocationContainer) StopRevokedNetworkRuntime(ctx context.Context, crew, slug string) error {
	c.stopping <- [2]string{crew, slug}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopped:
		return nil
	}
}

func TestNetworkRevocationStaysPendingUntilProviderConfirmsStop(t *testing.T) {
	s := newTestServerWithDeps(t)
	ctr := &networkRevocationContainer{stopping: make(chan [2]string, 1), stopped: make(chan struct{})}
	s.container = ctr
	mustExec(t, s.db, `INSERT INTO workspaces (id,name,slug) VALUES ('w','W','w')`)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,network_mode,allowed_domains,network_policy_revision,network_recycle_required,network_apply_state)
		VALUES ('c','w','C','eng','restricted','[]',1,1,'saved')`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- s.revokeCrewNetwork(ctx, "c") }()
	select {
	case identity := <-ctr.stopping:
		if identity != [2]string{"c", "eng"} {
			t.Fatalf("stop identity = %v", identity)
		}
	case err := <-finished:
		t.Fatalf("revocation finished before provider stop: %v", err)
	case <-ctx.Done():
		t.Fatal("provider stop was not requested")
	}
	if _, err := s.loadCrewRuntimeNetwork(ctx, "c"); err == nil {
		t.Fatal("runtime policy became available before provider confirmed stop")
	}
	close(ctr.stopped)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	network, err := s.loadCrewRuntimeNetwork(ctx, "c")
	if err != nil || network.Mode != "restricted" || len(network.AllowedDomains) != 0 {
		t.Fatalf("available policy after stop: %+v, %v", network, err)
	}
}

// stoppedNetworkRuntime reports that the crew has no runtime, the way the
// Docker provider does after the crew stopped on its idle timeout.
type stoppedNetworkRuntime struct {
	covSidecarContainer
	calls int
}

func (c *stoppedNetworkRuntime) WithIdleNetworkRuntime(_ context.Context, _, _ string, _ func() (provider.CrewConfig, error), apply func(string) error) error {
	c.calls++
	return apply("")
}

func TestApprovedSiteOnStoppedCrewBecomesAvailable(t *testing.T) {
	s := newTestServerWithDeps(t)
	rt := &stoppedNetworkRuntime{}
	s.container = rt
	var pokes atomic.Int32
	s.SetNetworkWaitPoker(func() { pokes.Add(1) })
	mustExec(t, s.db, `INSERT INTO workspaces (id,name,slug) VALUES ('w','W','w')`)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,network_mode,allowed_domains,network_runtime_domains,network_policy_revision,network_apply_state)
		VALUES ('c','w','C','c','restricted','["api.stripe.com"]','[]',2,'pending_idle')`)
	mustExec(t, s.db, `INSERT INTO crew_network_requests (id,crew_id,host,port,state,created_at,last_requested_at) VALUES ('r','c','api.stripe.com',443,'pending_idle','2026-12-06T10:00:00Z','2026-12-06T10:00:00Z')`)
	ctx := context.Background()
	if err := s.reconcilePendingNetworkPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	var crewState, requestState string
	var runtimeDomains sql.NullString
	if err := s.db.QueryRow(`SELECT network_apply_state,network_runtime_domains FROM crews WHERE id='c'`).Scan(&crewState, &runtimeDomains); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT state FROM crew_network_requests WHERE id='r'`).Scan(&requestState); err != nil {
		t.Fatal(err)
	}
	if crewState != "applied_on_next_start" || runtimeDomains.Valid || requestState != "active" {
		t.Fatalf("crew=%s runtime=%v request=%s, want applied_on_next_start, cleared runtime domains, active request", crewState, runtimeDomains, requestState)
	}
	// The waiting continuations start now, not on the queue's next sweep.
	if pokes.Load() == 0 {
		t.Fatal("the chat queue was not woken once the site became available")
	}
	// A crew waiting for its next start is settled: the reconciler leaves it alone.
	if err := s.reconcilePendingNetworkPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.calls != 1 {
		t.Fatalf("reconciler visited a settled crew again: %d calls", rt.calls)
	}
}

func TestSupersededNetworkRevisionIsNotRecorded(t *testing.T) {
	s := newTestServerWithDeps(t)
	s.container = &stoppedNetworkRuntime{}
	mustExec(t, s.db, `INSERT INTO workspaces (id,name,slug) VALUES ('w','W','w')`)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,network_mode,allowed_domains,network_policy_revision,network_apply_state)
		VALUES ('c','w','C','c','restricted','["a.example"]',3,'saved')`)
	s.applyCrewNetworkPolicy(context.Background(), networkApplyJob{crew: "c", workspace: "w", slug: "c", revision: 2})
	var state string
	if err := s.db.QueryRow(`SELECT network_apply_state FROM crews WHERE id='c'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "saved" {
		t.Fatalf("an older revision overwrote the state: %s", state)
	}
}
