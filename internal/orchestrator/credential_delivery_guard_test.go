package orchestrator

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// credentialValueReached reports whether value, in any form the credential
// writer uses, reached any exec the container saw.
func credentialValueReached(execs []recordedExec, value string) bool {
	enc := base64.StdEncoding.EncodeToString([]byte(value))
	for _, e := range execs {
		all := e.stdin + " " + strings.Join(e.cfg.Cmd, " ")
		if strings.Contains(all, value) || strings.Contains(all, enc) {
			return true
		}
	}
	return false
}

// The run read the credential when it was accepted; the credential was deleted
// (and removed from running containers) before the run reached preflight. The
// run must not write it back.
func TestPreparePreflightDirs_CredentialRemovedWhileStartingIsNotWritten(t *testing.T) {
	o, c, req := preflightFixture(t)
	req.Credentials = append(req.Credentials,
		Credential{ID: "c2", EnvVarName: "DB_PASSWORD", PlainValue: "still-granted-value", Type: "CLI_TOKEN"})
	var asked []string
	o.SetCredentialLiveness(func(_ context.Context, _ string, ids []string) (map[string]bool, error) {
		asked = ids
		return map[string]bool{"c2": true}, nil // c1 was removed meanwhile
	})

	if _, _, err := o.preparePreflightDirs(context.Background(), req, nil, true, false, "run-1"); err != nil {
		t.Fatalf("preparePreflightDirs: %v", err)
	}
	if strings.Join(asked, ",") != "c1,c2" {
		t.Errorf("liveness asked about %v, want [c1 c2]", asked)
	}
	execs := c.snapshot()
	if credentialValueReached(execs, "ghp_supersecret_value") {
		t.Fatal("a credential removed while the run was starting was written into the container")
	}
	if !credentialValueReached(execs, "still-granted-value") {
		t.Error("a credential that is still live was not written")
	}
}

// A check that cannot be answered writes nothing and fails the run.
func TestPreparePreflightDirs_UnconfirmedCredentialsAreNotWritten(t *testing.T) {
	o, c, req := preflightFixture(t)
	o.SetCredentialLiveness(func(context.Context, string, []string) (map[string]bool, error) {
		return nil, errors.New("database is locked")
	})
	if _, _, err := o.preparePreflightDirs(context.Background(), req, nil, true, false, "run-1"); err == nil {
		t.Fatal("the run started although its credentials could not be confirmed")
	}
	if credentialValueReached(c.snapshot(), "ghp_supersecret_value") {
		t.Fatal("a credential that could not be confirmed live was written")
	}
}

// The other half of the race: the run checked the credential while it was
// still live and is writing it when the delete commits. The removal must not
// run until the write has landed, or the write lands after it and stays.
func TestPreparePreflightDirs_RemovalWaitsForTheWriteInFlight(t *testing.T) {
	o, c, req := preflightFixture(t)
	o.SetCredentialLiveness(func(_ context.Context, _ string, ids []string) (map[string]bool, error) {
		live := map[string]bool{}
		for _, id := range ids {
			live[id] = true
		}
		return live, nil
	})
	writing := make(chan struct{})
	finishWrite := make(chan struct{})
	c.stdout = func(cfg provider.ExecConfig, stdin string) string {
		if strings.Contains(stdin, preflightStepMarker+preflightStepCredentials) {
			close(writing)
			<-finishWrite
		}
		return healthySidecarStdout(cfg, stdin)
	}

	runDone := make(chan error, 1)
	go func() {
		_, _, err := o.preparePreflightDirs(context.Background(), req, nil, true, false, "run-1")
		runDone <- err
	}()
	select {
	case <-writing:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never wrote its credentials")
	}

	removed := make(chan struct{})
	go func() {
		release, err := HoldCredentialRemoval(context.Background(), "c1")
		if err != nil {
			t.Error(err)
			return
		}
		close(removed)
		release()
	}()
	select {
	case <-removed:
		t.Fatal("the removal ran while the run was still writing the credential")
	case <-time.After(200 * time.Millisecond):
	}

	close(finishWrite)
	select {
	case <-removed:
	case <-time.After(5 * time.Second):
		t.Fatal("the removal never ran after the write landed")
	}
	if err := <-runDone; err != nil {
		t.Fatalf("preparePreflightDirs: %v", err)
	}
}

// mustHold returns a function that fails the test on a hold's error and
// otherwise returns its release: mustHold(t)(g.holdShared(...)).
func mustHold(t *testing.T) func(func(), error) func() {
	return func(release func(), err error) func() {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
}

func TestCredentialGuard_SharedHoldsBlockOnlyTheirRemoval(t *testing.T) {
	ctx := context.Background()
	g := newCredentialGuard()
	releaseA := mustHold(t)(g.holdShared(ctx, []string{"b", "a", "a"}))
	releaseB := mustHold(t)(g.holdShared(ctx, []string{"a"})) // deliveries never wait on each other

	other := make(chan struct{})
	go func() {
		release, _ := g.holdExclusive(ctx, "c")
		release()
		close(other)
	}()
	select {
	case <-other:
	case <-time.After(5 * time.Second):
		t.Fatal("a removal waited on a credential nobody delivers")
	}

	got := make(chan struct{})
	go func() {
		release, _ := g.holdExclusive(ctx, "a")
		release()
		close(got)
	}()
	releaseA()
	releaseA() // a second release is harmless
	select {
	case <-got:
		t.Fatal("the removal ran while a delivery still held the credential")
	case <-time.After(100 * time.Millisecond):
	}
	releaseB()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the removal never ran")
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.entries) != 0 {
		t.Errorf("guard kept %d entries after every hold was released", len(g.entries))
	}
}

// A removal that cannot get the credential before its deadline gives up and
// says so, rather than holding its request open; and giving up does not leave
// later deliveries waiting behind it.
func TestCredentialGuard_RemovalGivesUpAtItsDeadline(t *testing.T) {
	g := newCredentialGuard()
	releaseDelivery := mustHold(t)(g.holdShared(context.Background(), []string{"a"}))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := g.holdExclusive(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("removal hold = %v, want the deadline", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("removal waited %v past a 100ms deadline", waited)
	}

	// A delivery that arrives after the removal gave up is not blocked by it.
	sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer scancel()
	releaseLate := mustHold(t)(g.holdShared(sctx, []string{"a"}))
	releaseLate()
	releaseDelivery()

	// And the credential can be removed once nobody delivers it.
	release := mustHold(t)(g.holdExclusive(context.Background(), "a"))
	release()

	// A delivery also gives up at its deadline, holding nothing.
	releaseRemoval := mustHold(t)(g.holdExclusive(context.Background(), "b"))
	dctx, dcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer dcancel()
	if _, err := g.holdShared(dctx, []string{"a", "b"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delivery hold = %v, want the deadline", err)
	}
	releaseRemoval()
	release = mustHold(t)(g.holdExclusive(context.Background(), "a")) // "a" was released
	release()

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.entries) != 0 {
		t.Errorf("guard kept %d entries after every hold ended", len(g.entries))
	}
}

func TestWithoutRemovedCredentials_DropsMCPCredentialsToo(t *testing.T) {
	req := AgentRunRequest{
		Credentials: []Credential{{ID: "keep"}, {ID: "gone"}, {EnvVarName: "NO_ID"}},
		MCPServers: []MCPServerConfig{
			{Name: "a", Credential: &MCPCredential{CredentialID: "gone"}},
			{Name: "b", Credential: &MCPCredential{CredentialID: "keep"}},
		},
	}
	orig := req.MCPServers[0].Credential
	out, dropped := withoutRemovedCredentials(req, map[string]bool{"keep": true})
	if len(out.Credentials) != 2 || out.Credentials[0].ID != "keep" || out.Credentials[1].EnvVarName != "NO_ID" {
		t.Errorf("credentials = %+v", out.Credentials)
	}
	if out.MCPServers[0].Credential != nil || out.MCPServers[1].Credential == nil {
		t.Errorf("mcp servers = %+v", out.MCPServers)
	}
	if req.MCPServers[0].Credential != orig {
		t.Error("the caller's MCP servers were modified")
	}
	if strings.Join(dropped, ",") != "gone" {
		t.Errorf("dropped = %v, want [gone]", dropped)
	}
}
