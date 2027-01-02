package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/managedipc"
)

// composeManagedIPC prepares CREWSHIP_MANAGED_IPC, which the production
// Compose file sets (#5420). Unlike the managed overlay (BIND_CHECK) it never
// stops the server: a Compose file an operator changed (another crew network,
// a hostname override, a non-internal bridge) is reported, and the server runs
// without managed IPC as it did before. The error says why.
type composeManagedIPC struct {
	getenv   func(string) string
	discover func(context.Context) (managedipc.Endpoint, error)
	inspect  func(context.Context, managedipc.Endpoint) error
	load     func(string, managedipc.Endpoint) (*managedipc.Identity, error)
	logger   *slog.Logger
}

func newComposeManagedIPC(logger *slog.Logger) composeManagedIPC {
	return composeManagedIPC{getenv: os.Getenv, discover: managedipc.DiscoverEndpoint, inspect: managedipc.InspectEndpoint, load: managedipc.LoadOrInit, logger: logger}
}

func (c composeManagedIPC) prepare(ctx context.Context, root string, noDocker bool) (*managedipc.Identity, error) {
	if noDocker {
		return nil, errors.New("managed IPC requires the Docker provider")
	}
	var endpoint managedipc.Endpoint
	var err error
	if c.getenv(managedipc.AddrEnv) != "" {
		// A configured address is checked as reserved.
		if endpoint, err = managedipc.EndpointFromEnv(c.getenv); err != nil {
			return nil, err
		}
		if err := c.inspect(ctx, endpoint); err != nil {
			return nil, err
		}
	} else if endpoint, err = c.discover(ctx); err != nil {
		// Otherwise the address Docker gave this server on the crew bridge.
		return nil, err
	}
	_, dirErr := os.Lstat(filepath.Join(root, "managed-ipc"))
	id, err := c.load(root, endpoint)
	if err != nil {
		return nil, fmt.Errorf("managed IPC: %w", err)
	}
	if errors.Is(dirErr, os.ErrNotExist) && c.databaseExists() {
		// Expected once, on the upgrade that introduced managed IPC. Seen
		// again, the data directory lost its identity: running crews'
		// sidecars are replaced at their next run.
		c.logger.Warn("new managed IPC root created next to an existing database", "root", root)
	}
	return id, nil
}

func (c composeManagedIPC) databaseExists() bool {
	path, ok := sqliteFilePath(c.getenv("DATABASE_URL"))
	if !ok {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

func sqliteFilePath(url string) (string, bool) {
	const prefix = "file:"
	if len(url) <= len(prefix) || url[:len(prefix)] != prefix {
		return "", false
	}
	path := url[len(prefix):]
	for i := 0; i < len(path); i++ {
		if path[i] == '?' {
			path = path[:i]
			break
		}
	}
	return path, filepath.IsAbs(path)
}

// managedIPCConfigError is the configuration managed IPC cannot serve: crews
// must share the one internal crewship-agents bridge the server's endpoint is
// on, and crew tokens need a stable installation and internal token.
func managedIPCConfigError(cfg *config.Config) error {
	switch {
	case cfg.Container.InstanceID == "" || cfg.Auth.InternalToken == "":
		return errors.New("managed IPC requires a stable installation")
	case cfg.Container.Network != "crewship-agents":
		return fmt.Errorf("managed IPC requires crews on crewship-agents, not %q", cfg.Container.Network)
	case cfg.Container.SeparateCrewNetworks() || len(cfg.Container.CrewNetworkCrews) != 0:
		return errors.New("managed IPC requires only the shared internal crew network, not per-crew networks")
	}
	return nil
}
