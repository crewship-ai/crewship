package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// githubRunFresh is how long one answer serves the burst of requests that a
	// single gh or git command makes.
	githubRunFresh = 5 * time.Second
	// githubRunMaxAge bounds how old the server's confirmation of a run may be
	// while the server does not answer. Past it GitHub is refused: a lost end of
	// a run then costs at most this long.
	githubRunMaxAge = time.Minute

	// githubRunPathFmt asks which runs the server is executing, whoever started
	// them. The work ledger behind runAuthorityPathFmt knows only some of them.
	githubRunPathFmt = "/api/v1/internal/runs/%s/executing"
)

// githubRuns keeps the server's last word on each run. Nothing else counts as a
// confirmation: not a run announced here, not a token already used.
type githubRuns struct {
	ask runAuthority
	now func() time.Time

	flight singleflight.Group // one question per run at a time

	mu        sync.Mutex
	confirmed map[string]time.Time // when the question that got a yes was asked
	refused   map[string]time.Time // when the question that got a no was asked
}

func newGitHubRuns(ask runAuthority) *githubRuns {
	return &githubRuns{ask: ask, now: time.Now, confirmed: map[string]time.Time{}, refused: map[string]time.Time{}}
}

// newGitHubRunAuthority does not depend on CREWSHIP_SIDECAR_RUN_AUTHORITY.
// Without a server to ask it is nil, and every GitHub request is refused.
func newGitHubRunAuthority(ipc *IPCConfig) runAuthority {
	if ipc == nil || ipc.BaseURL == "" || ipc.Token == "" {
		return nil
	}
	return &hostRunAuthority{
		baseURL: strings.TrimSuffix(ipc.BaseURL, "/"),
		token:   ipc.Token,
		client:  ipc.client(&http.Client{Timeout: runAuthorityTimeout}),
		pathFmt: githubRunPathFmt,
	}
}

func (g *githubRuns) active(ctx context.Context, runID string, logger *slog.Logger) bool {
	if g == nil || g.ask == nil || runID == "" {
		return false
	}
	if g.fresh(runID) {
		return true
	}
	// The question outlives the request that asked it: others wait for the same
	// answer. The client's own timeout ends it.
	answer := g.flight.DoChan(runID, func() (any, error) {
		return g.fresh(runID) || g.confirm(context.WithoutCancel(ctx), runID, logger), nil
	})
	select {
	case <-ctx.Done():
		return false
	case got := <-answer:
		allowed, _ := got.Val.(bool)
		return allowed
	}
}

func (g *githubRuns) fresh(runID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	at, ok := g.confirmed[runID]
	return ok && g.now().Sub(at) < githubRunFresh
}

// confirm asks once and says whether the run may use GitHub now.
func (g *githubRuns) confirm(ctx context.Context, runID string, logger *slog.Logger) bool {
	asked := g.now()
	g.forgetOld(asked)
	active, err := g.ask.runIsActive(ctx, runID)
	if err == nil {
		return g.settle(runID, active, asked)
	}
	allowed := !errors.Is(err, errIPCPeer) && g.recent(runID)
	if logger != nil {
		logger.Warn("GitHub request: the server did not confirm the run", "run_id", runID, "allowed", allowed, "error", err)
	}
	return allowed
}

// recent reads the clock again: the question itself may have taken seconds.
func (g *githubRuns) recent(runID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	at, ok := g.confirmed[runID]
	return ok && g.now().Sub(at) < githubRunMaxAge
}

// forgetOld runs before every question, so runs nobody asks about any more do
// not pile up, whether or not the server answers. Nothing dropped here is still
// needed: a yes asked for that long ago is refused by its own age in settle.
func (g *githubRuns) forgetOld(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, answers := range []map[string]time.Time{g.confirmed, g.refused} {
		for id, at := range answers {
			if now.Sub(at) >= githubRunMaxAge {
				delete(answers, id)
			}
		}
	}
}

// settle records an answer and says whether it opens GitHub. Answers count in
// the order they were asked for, not the order they arrived: a yes older than a
// no, or too old itself, opens nothing, not even for its own request.
func (g *githubRuns) settle(runID string, active bool, asked time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !active {
		if at, ok := g.refused[runID]; !ok || asked.After(at) {
			g.refused[runID] = asked
		}
		if at, ok := g.confirmed[runID]; ok && !at.After(asked) {
			delete(g.confirmed, runID)
		}
		return false
	}
	if at, ok := g.refused[runID]; ok && !asked.After(at) {
		return false
	}
	if g.now().Sub(asked) >= githubRunMaxAge {
		return false
	}
	if at, ok := g.confirmed[runID]; !ok || asked.After(at) {
		g.confirmed[runID] = asked
	}
	return true
}
