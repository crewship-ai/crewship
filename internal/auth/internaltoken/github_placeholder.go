package internaltoken

import (
	"encoding/base64"
	"strings"
)

// GitHubPlaceholderPrefix marks the value an agent holds in place of its GitHub
// token. It says what it is, so nobody takes it for a token GitHub knows.
const GitHubPlaceholderPrefix = "crewship-github-placeholder."

// GitHubPlaceholder names one credential and carries the token of one run. Only
// the crew's own sidecar can turn it into access, and only while the run lasts.
func GitHubPlaceholder(routeKey, agentID, runID, credentialID string) string {
	token := DeriveLLMRunRouteToken(GitHubRouteKey(routeKey), agentID, runID)
	if token == "" || credentialID == "" {
		return ""
	}
	return GitHubPlaceholderPrefix + base64.RawURLEncoding.EncodeToString([]byte(credentialID)) + "." + token
}

// GitHubRouteKey separates the two uses of a crew's route key: a token for a
// model provider must not open GitHub, nor the other way round.
func GitHubRouteKey(routeKey string) string {
	if routeKey == "" {
		return ""
	}
	return routeKey + "|github"
}

// ParseGitHubPlaceholder verifies the run token and returns what it was made for.
func ParseGitHubPlaceholder(routeKey, value string) (agentID, runID, credentialID string, ok bool) {
	rest, found := strings.CutPrefix(value, GitHubPlaceholderPrefix)
	if !found || routeKey == "" {
		return "", "", "", false
	}
	encoded, token, found := strings.Cut(rest, ".")
	id, err := base64.RawURLEncoding.DecodeString(encoded)
	if !found || err != nil || len(id) == 0 {
		return "", "", "", false
	}
	agentID, runID, ok = ValidateLLMRunRouteToken(GitHubRouteKey(routeKey), token)
	if !ok {
		return "", "", "", false
	}
	return agentID, runID, string(id), true
}
