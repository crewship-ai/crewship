package sidecar

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/crewship-ai/crewship/internal/githubbroker"
)

// GitHubBrokerConfig turns the broker on. Empty fields take the defaults.
type GitHubBrokerConfig struct {
	Dir  string `json:"dir,omitempty"`
	Addr string `json:"addr,omitempty"`
}

// startGitHubBroker returns an error rather than leaving the broker out: the
// agents were given placeholders, and a sidecar without the broker would look
// healthy while every GitHub call failed.
func (s *Server) startGitHubBroker(ctx context.Context) error {
	dir, addr := s.githubBroker.Dir, s.githubBroker.Addr
	if dir == "" {
		dir = githubbroker.Dir
	}
	if addr == "" {
		addr = githubbroker.GitAddr
	}
	// The parent is sticky, so what another user planted here cannot be removed
	// and Mkdir refuses it. What an earlier sidecar left is replaced.
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("GitHub broker folder: %w", err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return fmt.Errorf("GitHub broker folder: %w", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf("GitHub broker folder: %w", err)
	}
	ca, err := newGitHubCA()
	if err != nil {
		return fmt.Errorf("GitHub broker certificate: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, githubbroker.CA), ca.pem, 0o644); err != nil {
		return fmt.Errorf("GitHub broker certificate: %w", err)
	}
	ghDir := filepath.Join(dir, githubbroker.GHConfig)
	if err := os.Mkdir(ghDir, 0o755); err != nil {
		return fmt.Errorf("GitHub broker gh configuration: %w", err)
	}
	if err := os.WriteFile(filepath.Join(ghDir, "config.yml"), []byte("version: 1\ngit_protocol: https\nprompt: disabled\nhttp_unix_socket: "+filepath.Join(dir, githubbroker.Socket)+"\n"), 0o644); err != nil {
		return fmt.Errorf("GitHub broker gh configuration: %w", err)
	}
	git, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("GitHub broker port: %w", err)
	}
	socket := filepath.Join(dir, githubbroker.Socket)
	api, err := net.Listen("unix", socket)
	if err != nil {
		_ = git.Close()
		return fmt.Errorf("GitHub broker socket: %w", err)
	}
	// The agent is another user. Opening the socket grants nothing.
	if err := os.Chmod(socket, 0o666); err != nil {
		_, _ = git.Close(), api.Close()
		return fmt.Errorf("GitHub broker socket: %w", err)
	}

	b := newGitHubBroker(s.githubToken, s.proxy.dialSSRF, s.logger)
	b.permit, b.seen = s.proxy.permitGitHub, s.proxy.seenGitHub
	if s.githubUpstream != nil {
		b.transport = s.githubUpstream
	}
	apiServer := &http.Server{Handler: b.API(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	go func() { _ = apiServer.Serve(api) }()
	go func() { _ = b.serveGit(ctx, git, ca) }()
	go func() { <-ctx.Done(); _ = apiServer.Close() }()
	s.logger.Info("GitHub broker started", "git_addr", git.Addr().String())
	return nil
}

// permitGitHub holds gh and git to the crew's allowed domains, like every other
// request of the crew.
func (p *Proxy) permitGitHub(w http.ResponseWriter, r *http.Request, host string) bool {
	if p.freeMode || p.allowlist.IsAllowed(host) {
		return true
	}
	p.logger.Warn("blocked GitHub request: domain not allowed", "host", host)
	p.seenGitHub(host, r.Method, http.StatusForbidden, true)
	p.denyNetwork(w, r, host, 443)
	return false
}

func (p *Proxy) seenGitHub(host, method string, status int, denied bool) {
	if p.onEgress != nil {
		p.onEgress(host, method, "", status, denied)
	}
}
