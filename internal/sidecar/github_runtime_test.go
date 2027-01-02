package sidecar

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/githubbroker"
)

type githubUpstreamFunc func(*http.Request) (*http.Response, error)

func (f githubUpstreamFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// brokerDir is short: a unix socket's path has a small limit.
func brokerDir(t *testing.T) string {
	t.Helper()
	parent, err := os.MkdirTemp("/tmp", "ghb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	return filepath.Join(parent, "b")
}

func startBrokerServer(t *testing.T, dir string, policy *NetworkPolicyConfig, upstream http.RoundTripper) *Server {
	t.Helper()
	s := NewServer(ServerConfig{
		Addr: "127.0.0.1:0", Logger: covLogger(), RouteAuth: &RouteAuth{Key: scopeRouteKey}, NetworkPolicy: policy,
		Credentials:  []Credential{{ID: "gh", Provider: ProviderGitHub, Token: githubDecoy}},
		GitHubBroker: &GitHubBrokerConfig{Dir: dir, Addr: "127.0.0.1:0"},
	})
	s.githubUpstream = upstream
	s.runs = newRunRegistry()
	s.runs.start("run-a", runState{})
	s.githubRuns = newGitHubRuns(&fakeAuthority{active: true})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-s.Ready():
	case err := <-done:
		done <- err
		t.Fatalf("the sidecar did not start: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the sidecar did not start in time")
	}
	return s
}

func askThroughSocket(t *testing.T, dir string) (int, string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, githubbroker.Socket))
	}}}
	req, err := http.NewRequest(http.MethodGet, "http://api.github.com/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "token "+internaltoken.GitHubPlaceholder(scopeRouteKey, "agent-a", "run-a", "gh"))
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func TestGitHubBrokerRunsInTheSidecar(t *testing.T) {
	dir := brokerDir(t)
	var sent string
	startBrokerServer(t, dir, &NetworkPolicyConfig{Mode: "free"}, githubUpstreamFunc(func(r *http.Request) (*http.Response, error) {
		sent = r.URL.String() + " " + r.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("octocat"))}, nil
	}))
	if code, body := askThroughSocket(t, dir); code != http.StatusOK || body != "octocat" {
		t.Fatalf("answered %d %q", code, body)
	}
	if want := "https://api.github.com/user Bearer " + githubDecoy; sent != want {
		t.Errorf("GitHub got %q, want %q", sent, want)
	}
	// What the agent can read there must not hold the token.
	pem, err := os.ReadFile(filepath.Join(dir, githubbroker.CA))
	if err != nil || !strings.HasPrefix(string(pem), "-----BEGIN CERTIFICATE-----") || strings.Contains(string(pem), "PRIVATE KEY") {
		t.Errorf("certificate file: %v %q", err, pem)
	}
}

func TestGitHubBrokerKeepsTheCrewsDomainRules(t *testing.T) {
	for _, c := range []struct {
		name    string
		domains []string
		want    int
	}{{"not on the list", nil, http.StatusForbidden}, {"on the list", []string{"api.github.com"}, http.StatusOK}} {
		t.Run(c.name, func(t *testing.T) {
			dir, asked := brokerDir(t), false
			startBrokerServer(t, dir, &NetworkPolicyConfig{Mode: "restricted", AllowedDomains: c.domains}, githubUpstreamFunc(func(*http.Request) (*http.Response, error) {
				asked = true
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
			}))
			code, body := askThroughSocket(t, dir)
			if code != c.want || asked != (c.want == http.StatusOK) {
				t.Errorf("answered %d %q, GitHub asked: %v", code, body, asked)
			}
			if c.want == http.StatusForbidden && !strings.Contains(body, "network_policy") {
				t.Errorf("the refusal does not name the network policy: %q", body)
			}
		})
	}
}

// Without the broker every GitHub call would fail while the sidecar looked
// healthy, so it must not start.
func TestSidecarDoesNotStartWithoutItsGitHubBroker(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	s := NewServer(ServerConfig{Addr: "127.0.0.1:0", Logger: covLogger(), GitHubBroker: &GitHubBrokerConfig{Dir: brokerDir(t), Addr: taken.Addr().String()}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err == nil || !strings.Contains(err.Error(), "GitHub broker") {
		t.Errorf("Start returned %v", err)
	}
	select {
	case <-s.Ready():
		t.Error("the sidecar reported it was ready")
	default:
	}
}

func TestSidecarWithoutTheSettingHasNoGitHubBroker(t *testing.T) {
	if s := NewServer(ServerConfig{Addr: "127.0.0.1:0", Logger: covLogger()}); s.githubBroker != nil {
		t.Error("the broker is on without being asked for")
	}
}
