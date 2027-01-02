package sidecar

import (
	"context"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/githubbroker"
)

// ProviderGitHub is a GitHub token the broker holds. No model route serves it.
const ProviderGitHub ProviderType = githubbroker.Provider

// githubToken decides one request: the placeholder was made for this crew, its
// run is active, and the credential it names is granted to its agent now.
//
// It is stricter than the model routes, which let a known run in for as long as
// the server does not answer: here the server must have confirmed the run within
// githubRunMaxAge, so a lost end of a run does not keep GitHub open.
func (s *Server) githubToken(ctx context.Context, placeholder string) (string, bool) {
	if s.routeAuth == nil || s.runs == nil {
		return "", false
	}
	agentID, runID, credentialID, ok := internaltoken.ParseGitHubPlaceholder(s.routeAuth.Key, placeholder)
	if !ok {
		return "", false
	}
	s.runs.ensureDurable(s.ipc, s.logger)
	if !s.runs.current(ctx, runID) || !s.githubRuns.active(ctx, runID, s.logger) {
		return "", false
	}
	cred := s.credStore.SelectAccount(ProviderGitHub, credentialID, agentID)
	if cred == nil {
		return "", false
	}
	s.registerRunFromToken(runID, agentID)
	return cred.Token, true
}
