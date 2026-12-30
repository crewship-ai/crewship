package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/managedipc"
)

// Every way the production Compose file can disagree with managed IPC is an
// error prepare reports, which the server logs and serves without managed IPC
// (#5420); none of them is fatal there. The overlay keeps its strict checks.
func TestComposeManagedIPCMismatchesAreReported(t *testing.T) {
	ep, _ := managedipc.ParseEndpoint("172.19.0.2")
	ok := func(context.Context) (managedipc.Endpoint, error) { return ep, nil }
	fail := func(msg string) func(context.Context) (managedipc.Endpoint, error) {
		return func(context.Context) (managedipc.Endpoint, error) { return managedipc.Endpoint{}, errors.New(msg) }
	}
	for name, c := range map[string]struct {
		noDocker bool
		env      map[string]string
		discover func(context.Context) (managedipc.Endpoint, error)
		inspect  error
		want     string
	}{
		"no Docker":              {noDocker: true, discover: ok, want: "Docker provider"},
		"hostname override":      {discover: fail("managed IPC requires Docker's default container hostname"), want: "hostname"},
		"proxy without NETWORKS": {discover: fail("inspect crewship-agents: 403 Forbidden"), want: "403"},
		"bridge not internal":    {discover: fail("managed IPC requires this server to hold 172.19.0.2 alone on the internal crewship-agents bridge"), want: "internal"},
		"bad pinned address":     {env: map[string]string{managedipc.AddrEnv: "8.8.8.8"}, discover: ok, want: "private"},
		"pinned not reserved":    {env: map[string]string{managedipc.AddrEnv: "172.19.0.2"}, discover: ok, inspect: errors.New("outside the bridge's ip_range"), want: "ip_range"},
	} {
		t.Run(name, func(t *testing.T) {
			loaded := false
			p := composeManagedIPC{
				getenv:   func(k string) string { return c.env[k] },
				discover: c.discover,
				inspect:  func(context.Context, managedipc.Endpoint) error { return c.inspect },
				load: func(string, managedipc.Endpoint) (*managedipc.Identity, error) {
					loaded = true
					return nil, nil
				},
				logger: slog.New(slog.NewTextHandler(new(bytes.Buffer), nil)),
			}
			_, err := p.prepare(t.Context(), t.TempDir(), c.noDocker)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if loaded {
				t.Fatal("identity created despite the mismatch")
			}
		})
	}
}

func TestManagedIPCConfigError(t *testing.T) {
	good := func() *config.Config {
		cfg := &config.Config{}
		cfg.Container.InstanceID, cfg.Auth.InternalToken, cfg.Container.Network = "inst", "tok", "crewship-agents"
		return cfg
	}
	if err := managedIPCConfigError(good()); err != nil {
		t.Fatalf("production Compose configuration refused: %v", err)
	}
	for name, mutate := range map[string]func(*config.Config){
		"custom crew network": func(c *config.Config) { c.Container.Network = "my-crews" },
		"crew network all":    func(c *config.Config) { c.Container.CrewNetworkAll = new(true) },
		"per-crew networks":   func(c *config.Config) { c.Container.CrewNetworkCrews = []string{"a"} },
		"no internal token":   func(c *config.Config) { c.Auth.InternalToken = "" },
		"no stable instance":  func(c *config.Config) { c.Container.InstanceID = "" },
	} {
		cfg := good()
		mutate(cfg)
		if managedIPCConfigError(cfg) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Creating the identity beside an existing database is expected once, on the
// upgrade; it is logged so a lost identity later is visible.
func TestComposeManagedIPCWarnsOnNewRootBesideDatabase(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "crewship.db")
	if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ep, _ := managedipc.ParseEndpoint("172.19.0.2")
	var logs bytes.Buffer
	p := composeManagedIPC{
		getenv:   func(k string) string { return map[string]string{"DATABASE_URL": "file:" + db + "?_fk=1"}[k] },
		discover: func(context.Context) (managedipc.Endpoint, error) { return ep, nil },
		load:     managedipc.LoadOrInit,
		logger:   slog.New(slog.NewTextHandler(&logs, nil)),
	}
	if _, err := p.prepare(t.Context(), root, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "new managed IPC root created next to an existing database") {
		t.Fatalf("no warning: %s", logs.String())
	}
	logs.Reset()
	if _, err := p.prepare(t.Context(), root, false); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Fatalf("warned again for an existing root: %s", logs.String())
	}
}
