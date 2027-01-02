package sidecar

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recheckProxy is a crew's sidecar started for agent A, with a server that
// answers with the given grants for the one credential it holds.
func recheckProxy(t *testing.T, answer func() (int, string)) (*Server, *Proxy, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var asked, forwarded atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		status, grants := answer()
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"version":1,"grants":{"key":%s}}`, grants)
	}))
	t.Cleanup(backend.Close)
	s := newJournalTestServer(backend.URL)
	s.ipc.CrewID = "crew"
	s.routeAuth = &RouteAuth{Key: scopeRouteKey}
	s.runs = newRunRegistry()
	s.credStore = NewCredStore()
	s.credStore.Load([]Credential{{ID: "key", Provider: ProviderOpenAICompat, Token: "synthetic",
		BaseURL: "https://models.example/v1", AgentGrants: map[string]string{scopeAgentA: ""}}})
	p := NewProxy(ProxyConfig{CredStore: s.credStore, Allowlist: NewDomainAllowlist(nil), Logger: covLogger(), FreeMode: true,
		ResolveLLMIdentity: s.llmRouteIdentity, RecheckGrants: s.recheckCredentialGrants, ConfigFingerprint: scopeConfigFP})
	p.transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		forwarded.Add(1)
		return jsonUpstreamResponse(http.StatusOK, "application/json", `{}`, nil), nil
	})
	return s, p, &asked, &forwarded
}

func modelCall(p *Proxy, agent string) int {
	w := httptest.NewRecorder()
	p.ServeHTTP(w, scopeRouteRequest(agent))
	return w.Code
}

// An agent that got the crew's credential after the sidecar started works at
// once, not after the next poll.
func TestLLMRoute_AgentGrantedWhileRunningIsServedAtOnce(t *testing.T) {
	_, p, asked, _ := recheckProxy(t, func() (int, string) {
		return 200, fmt.Sprintf(`{%q:"",%q:""}`, scopeAgentA, scopeAgentB)
	})
	if code := modelCall(p, scopeAgentA); code != 200 || asked.Load() != 0 {
		t.Fatalf("a granted agent: status %d after %d questions, want 200 after none", code, asked.Load())
	}
	for range 2 {
		if code := modelCall(p, scopeAgentB); code != 200 {
			t.Fatalf("the new agent: status %d, want 200", code)
		}
	}
	if asked.Load() != 1 {
		t.Fatalf("asked %d times, want once", asked.Load())
	}
}

// The question never widens access: a refusal, an outage and an unknown caller
// stay refused, and many refused requests share an answer.
func TestLLMRoute_RecheckKeepsRefusing(t *testing.T) {
	for name, answer := range map[string]func() (int, string){
		"not granted": func() (int, string) { return 200, fmt.Sprintf(`{%q:""}`, scopeAgentA) },
		"expired": func() (int, string) {
			return 200, fmt.Sprintf(`{%q:"",%q:%q}`, scopeAgentA, scopeAgentB, time.Now().Add(-time.Minute).Format(time.RFC3339))
		},
		"outage": func() (int, string) { return 503, fmt.Sprintf(`{%q:""}`, scopeAgentB) },
	} {
		t.Run(name, func(t *testing.T) {
			_, p, asked, forwarded := recheckProxy(t, answer)
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					if code := modelCall(p, scopeAgentB); code != http.StatusServiceUnavailable {
						t.Errorf("status %d, want 503", code)
					}
				})
			}
			wg.Wait()
			// One question for those already waiting, one for those that came during it.
			if forwarded.Load() != 0 || asked.Load() < 1 || asked.Load() > 2 {
				t.Fatalf("forwarded %d and asked %d times, want 0 and at most 2", forwarded.Load(), asked.Load())
			}
			if code := modelCall(p, scopeAgentA); code != 200 {
				t.Fatalf("the granted agent: status %d, want 200", code)
			}
		})
	}
}

// A revocation the question happens to bring is applied to everyone.
func TestLLMRoute_RecheckAppliesRevocation(t *testing.T) {
	_, p, _, _ := recheckProxy(t, func() (int, string) { return 200, fmt.Sprintf(`{%q:""}`, scopeAgentB) })
	if code := modelCall(p, scopeAgentB); code != 200 {
		t.Fatalf("the new agent: status %d, want 200", code)
	}
	if code := modelCall(p, scopeAgentA); code != http.StatusServiceUnavailable {
		t.Fatalf("the revoked agent: status %d, want 503", code)
	}
}

// A grant given just after the server's last answer is found by the next
// request. It waits out the interval instead of being refused.
func TestLLMRoute_GrantJustAfterAnAnswerIsNotMissed(t *testing.T) {
	var granted atomic.Bool
	_, p, asked, _ := recheckProxy(t, func() (int, string) {
		if granted.Load() {
			return 200, fmt.Sprintf(`{%q:"",%q:""}`, scopeAgentA, scopeAgentB)
		}
		return 200, fmt.Sprintf(`{%q:""}`, scopeAgentA)
	})
	if code := modelCall(p, scopeAgentB); code != http.StatusServiceUnavailable {
		t.Fatalf("before the grant: status %d, want 503", code)
	}
	granted.Store(true)
	if code := modelCall(p, scopeAgentB); code != 200 || asked.Load() != 2 {
		t.Fatalf("just after the grant: status %d after %d questions, want 200 after 2", code, asked.Load())
	}
}
