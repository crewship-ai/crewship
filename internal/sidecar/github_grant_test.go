package sidecar

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

func newGitHubGrantServer(creds ...Credential) *Server {
	s := &Server{routeAuth: &RouteAuth{Key: scopeRouteKey}, runs: newRunRegistry(), credStore: NewCredStore(), logger: covLogger()}
	s.githubRuns = newGitHubRuns(&fakeAuthority{active: true})
	s.credStore.Load(creds)
	return s
}

func TestGitHubGrantFollowsTheRunAndTheCredential(t *testing.T) {
	mine := Credential{ID: "gh:mine", Provider: ProviderGitHub, Token: githubDecoy, AgentIDs: []string{"agent-a"}}
	other := Credential{ID: "gh-other", Provider: ProviderGitHub, Token: "ghp_other", AgentIDs: []string{"agent-b"}}
	lapsed := Credential{ID: "gh-lapsed", Provider: ProviderGitHub, Token: "ghp_lapsed", LeaseExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}
	model := Credential{ID: "model", Provider: ProviderOpenAI, Token: "sk-model"}
	place := func(agent, run, cred string) string {
		return internaltoken.GitHubPlaceholder(scopeRouteKey, agent, run, cred)
	}
	cases := []struct {
		name, placeholder, want string
	}{
		{"its own run and credential", place("agent-a", "run-a", mine.ID), githubDecoy},
		{"a credential of another agent", place("agent-a", "run-a", other.ID), ""},
		{"a lapsed lease", place("agent-a", "run-a", lapsed.ID), ""},
		{"a model's credential", place("agent-a", "run-a", model.ID), ""},
		{"a credential that is not here", place("agent-a", "run-a", "gone"), ""},
		{"an ended run", place("agent-a", "run-ended", mine.ID), ""},
		{"another crew's key", internaltoken.GitHubPlaceholder("another-key", "agent-a", "run-a", mine.ID), ""},
		{"a changed ending", place("agent-a", "run-a", mine.ID) + "0", ""},
		{"a model route token", internaltoken.DeriveLLMRunRouteToken(scopeRouteKey, "agent-a", "run-a"), ""},
		{"nothing", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newGitHubGrantServer(mine, other, lapsed, model)
			s.runs.start("run-a", runState{})
			s.runs.start("run-ended", runState{})
			s.runs.end("run-ended")
			got, ok := s.githubToken(context.Background(), c.placeholder)
			if got != c.want || ok != (c.want != "") {
				t.Errorf("got %q %v, want %q", got, ok, c.want)
			}
		})
	}
}

func TestGitHubGrantStopsWhenWithdrawn(t *testing.T) {
	s := newGitHubGrantServer(Credential{ID: "gh", Provider: ProviderGitHub, Token: githubDecoy})
	s.runs.start("run-a", runState{})
	p := internaltoken.GitHubPlaceholder(scopeRouteKey, "agent-a", "run-a", "gh")
	if _, ok := s.githubToken(context.Background(), p); !ok {
		t.Fatal("refused before anything was withdrawn")
	}
	s.credStore.Remove("gh")
	if _, ok := s.githubToken(context.Background(), p); ok {
		t.Error("the withdrawn credential was still given out")
	}
}

// githubRunRig is one agent's run with a valid grant and a clock the test moves.
func githubRunRig(authority runAuthority) (use func() bool, wait func(time.Duration), s *Server) {
	clock := time.Now()
	s = newGitHubGrantServer(Credential{ID: "gh", Provider: ProviderGitHub, Token: githubDecoy})
	s.githubRuns = newGitHubRuns(authority)
	s.githubRuns.now = func() time.Time { return clock }
	s.runs.start("run-a", runState{})
	p := internaltoken.GitHubPlaceholder(scopeRouteKey, "agent-a", "run-a", "gh")
	return func() bool { _, ok := s.githubToken(context.Background(), p); return ok }, func(d time.Duration) { clock = clock.Add(d) }, s
}

// The end of a run is announced best effort. Here it never arrives: the sidecar
// still holds the run as live and the grant is still valid.
func TestGitHubGrantEndsWhenTheEndOfTheRunWasLost(t *testing.T) {
	server := &fakeAuthority{active: true}
	use, wait, _ := githubRunRig(server)
	if !use() {
		t.Fatal("a run the server is executing was refused")
	}
	server.set(false, nil)
	wait(githubRunFresh)
	if use() {
		t.Error("the run ended on the server, the grant went on")
	}
	server.set(false, errors.New("no answer"))
	if use() {
		t.Error("the refused run was let in once the server stopped answering")
	}
}

func TestGitHubGrantOutlastsAnOutageOnlyBriefly(t *testing.T) {
	server := &fakeAuthority{active: true}
	use, wait, s := githubRunRig(server)
	if !use() {
		t.Fatal("a run the server is executing was refused")
	}
	server.set(false, errors.New("no answer"))
	wait(githubRunMaxAge - time.Second)
	if !use() {
		t.Error("a run confirmed less than a minute ago was refused")
	}
	// Neither that use nor a model route is a new confirmation.
	s.registerRunFromToken("run-a", "agent-a")
	wait(time.Second)
	if use() {
		t.Error("an old confirmation still opens GitHub")
	}
	server.set(true, nil)
	if !use() {
		t.Error("the server answers again and the run is still refused")
	}
}

func TestGitHubGrantNeedsTheServersConfirmation(t *testing.T) {
	down := &fakeAuthority{}
	down.set(false, errors.New("no answer"))
	stranger := &fakeAuthority{active: true}
	stranger.set(false, errIPCPeer)
	for name, authority := range map[string]runAuthority{"no server": nil, "no answer yet": down, "another process answers": stranger} {
		if use, _, _ := githubRunRig(authority); use() {
			t.Errorf("%s: a run known only here was let in", name)
		}
	}
	// The sidecar's switch for the work ledger has no say.
	t.Setenv(runAuthorityEnv, "")
	if newGitHubRunAuthority(&IPCConfig{BaseURL: "http://127.0.0.1:1", Token: "t"}) == nil {
		t.Error("the server is not asked unless the run authority is on")
	}
}

// heldAuthority hands out each question so that a test answers it when it wants.
type heldAuthority struct{ asked chan chan heldAnswer }

type heldAnswer struct {
	active bool
	err    error
}

// Like the real client, it gives up with the context it was asked under.
func (h heldAuthority) runIsActive(ctx context.Context, _ string) (bool, error) {
	reply := make(chan heldAnswer)
	h.asked <- reply
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case got := <-reply:
		return got.active, got.err
	}
}

func TestGitHubGrantAsksOncePerBurst(t *testing.T) {
	server := heldAuthority{asked: make(chan chan heldAnswer, 32)}
	use, wait, _ := githubRunRig(server)
	for round, answer := range []heldAnswer{{active: true}, {err: errors.New("no answer")}, {active: false}} {
		const requests = 16
		got := make(chan bool, requests)
		for range requests {
			go func() { got <- use() }()
		}
		first := <-server.asked
		select {
		case <-server.asked:
			t.Fatalf("round %d: a second question about the same run while one was open", round)
		case <-time.After(50 * time.Millisecond):
		}
		first <- answer
		want := answer.active || answer.err != nil // The outage follows a fresh yes.
		for range requests {
			select {
			case open := <-got:
				if open != want {
					t.Errorf("round %d: a request got %v, want %v", round, open, want)
				}
			case late := <-server.asked: // It came after the others were answered.
				late <- answer
				if got := <-got; got != want {
					t.Errorf("round %d: a late request got %v, want %v", round, got, want)
				}
			}
		}
		if answer.active && len(server.asked) != 0 {
			t.Errorf("round %d: a fresh yes was asked for again", round)
		}
		wait(githubRunFresh)
	}
}

// A no that came first must hold against a yes that was asked for earlier.
func TestGitHubGrantAnswersCountInTheOrderAsked(t *testing.T) {
	server := heldAuthority{asked: make(chan chan heldAnswer, 1)}
	clock := time.Now()
	g := newGitHubRuns(server)
	g.now = func() time.Time { return clock }
	ask := func() (chan heldAnswer, chan bool) {
		got := make(chan bool, 1)
		go func() { got <- g.confirm(context.Background(), "run-a", nil) }()
		return <-server.asked, got
	}
	older, olderGot := ask()
	clock = clock.Add(time.Second)
	newer, newerGot := ask()
	newer <- heldAnswer{active: false}
	if <-newerGot {
		t.Fatal("a no opened GitHub")
	}
	older <- heldAnswer{active: true}
	if <-olderGot {
		t.Error("the older yes opened GitHub for its own request")
	}
	clock = clock.Add(time.Second)
	outage, outageGot := ask()
	outage <- heldAnswer{err: errors.New("no answer")}
	if <-outageGot {
		t.Error("the older yes opened GitHub again during the outage")
	}
	slow, slowGot := ask()
	clock = clock.Add(githubRunMaxAge)
	slow <- heldAnswer{active: true}
	if <-slowGot {
		t.Error("a yes that took a minute to arrive opened GitHub")
	}
}

// One request that gives up must not take the answer from the others.
func TestGitHubGrantOutlivesARequestThatGaveUp(t *testing.T) {
	server := heldAuthority{asked: make(chan chan heldAnswer, 1)}
	g := newGitHubRuns(server)
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp, other := make(chan bool, 1), make(chan bool, 1)
	go func() { gaveUp <- g.active(ctx, "run-a", nil) }()
	question := <-server.asked
	cancel()
	if <-gaveUp {
		t.Error("a request without an answer was let in")
	}
	go func() { other <- g.active(context.Background(), "run-a", nil) }()
	select {
	case question <- heldAnswer{active: true}:
	case <-time.After(5 * time.Second):
		t.Fatal("the shared question ended with the request that started it")
	}
	select {
	case open := <-other:
		if !open {
			t.Error("the other request was refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other request never got an answer")
	}
}

func TestGitHubGrantForgetsRunsNobodyAsksAbout(t *testing.T) {
	server := &fakeAuthority{active: true}
	clock := time.Now()
	g := newGitHubRuns(server)
	g.now = func() time.Time { return clock }
	for i := range 50 {
		server.set(i%2 == 0, nil)
		g.confirm(context.Background(), fmt.Sprint("run-", i), nil)
	}
	if len(g.confirmed) != 25 || len(g.refused) != 25 {
		t.Fatalf("%d confirmed and %d refused runs are kept, want 25 and 25", len(g.confirmed), len(g.refused))
	}
	clock = clock.Add(githubRunMaxAge)
	server.set(false, errors.New("no answer"))
	g.confirm(context.Background(), "run-new", nil)
	if len(g.confirmed)+len(g.refused) != 0 {
		t.Errorf("%d old answers are still kept after an outage", len(g.confirmed)+len(g.refused))
	}
}

// A placeholder is no key for a model provider.
func TestGitHubPlaceholderOpensNoModelRoute(t *testing.T) {
	s := newGitHubGrantServer()
	s.runs.start("run-a", runState{})
	r := scopeRouteRequest("agent-a")
	r.Header.Set("Authorization", "Bearer "+internaltoken.GitHubPlaceholder(scopeRouteKey, "agent-a", "run-a", "gh")+internaltoken.RouteFingerprintDelimiter+scopeConfigFP)
	if _, _, _, ok := s.llmRouteIdentity(r); ok {
		t.Error("the placeholder was taken for a model route token")
	}
}
