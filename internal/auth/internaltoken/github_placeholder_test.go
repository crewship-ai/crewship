package internaltoken

import (
	"strings"
	"testing"
)

func TestGitHubPlaceholderIsBoundToItsCrewRunAndCredential(t *testing.T) {
	key, other := DeriveLLMRouteKey("master", "ws", "crew"), DeriveLLMRouteKey("master", "ws", "other")
	p := GitHubPlaceholder(key, "agent", "run", "cred")
	agent, run, cred, ok := ParseGitHubPlaceholder(key, p)
	if !ok || agent != "agent" || run != "run" || cred != "cred" {
		t.Fatalf("parsed %q %q %q %v from %q", agent, run, cred, ok, p)
	}
	if _, _, _, ok := ParseGitHubPlaceholder(other, p); ok {
		t.Error("another crew's key accepts it")
	}
	bad := map[string]string{"empty": "", "a real token": "ghp_" + "0123456789", "cut short": p[:len(p)-1], "longer": p + "A", "prefix only": GitHubPlaceholderPrefix}
	// The credential's name is not signed: the sidecar checks on every request
	// that the agent has been given the one it names.
	for i := strings.LastIndex(p, p[strings.Index(p[len(GitHubPlaceholderPrefix):], ".")+len(GitHubPlaceholderPrefix):]) + 1; i < len(p)-1; i++ {
		c := "A"
		if p[i] == 'A' {
			c = "B"
		}
		bad["changed at "+strings.Repeat(".", i)] = p[:i] + c + p[i+1:]
	}
	for name, v := range bad {
		if _, _, _, ok := ParseGitHubPlaceholder(key, v); ok {
			t.Errorf("%s: accepted %q", name, v)
		}
	}
	if GitHubPlaceholder("", "agent", "run", "cred") != "" || GitHubPlaceholder(key, "agent", "run", "") != "" {
		t.Error("a placeholder was made without a key or a credential")
	}
}
