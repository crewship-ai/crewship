//go:build integration && linux

package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

const (
	cleanupImage      = "alpine@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6"
	cleanupUser       = "1001:1001"
	cleanupOwnerLabel = "crewship.test.cleanup"
	cleanupRoleLabel  = "crewship.test.cleanup.role"
)

var cleanupFullID = regexp.MustCompile("^[0-9a-f]{64}$")

func cleanupEngine(t *testing.T, ctx context.Context) *client.Client {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("CREWSHIP_TEST_DISPOSABLE_DOCKER") != "1" {
		t.Fatal("requires an explicitly disposable GitHub-hosted Docker runner")
	}
	const socket = "/var/run/docker.sock"
	st, err := os.Lstat(socket)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatal("requires a local root-owned Docker socket")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Fatal("missing local hostname")
	}
	// Do not load Docker environment settings or discover unrelated containers.
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	cli, err := client.New(client.WithHost("unix://"+socket), client.WithHTTPClient(&http.Client{
		Transport: cleanupInspectTransport{base: transport}, CheckRedirect: client.CheckRedirect,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil || info.Info.Name != host || info.Info.OSType != "linux" {
		t.Fatalf("expected a local Linux daemon: %v", err)
	}
	return cli
}

type cleanupSandbox struct {
	cli                            *client.Client
	name, owner, role, id, imageID string
}

func (s *cleanupSandbox) inspect(ctx context.Context) (container.InspectResponse, error) {
	r, err := s.cli.ContainerInspect(ctx, s.name, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, err
	}
	c := r.Container
	if !cleanupFullID.MatchString(c.ID) || (s.id != "" && c.ID != s.id) ||
		c.Name != "/"+s.name || c.Image != s.imageID || c.Config == nil || c.Config.User != cleanupUser ||
		c.Config.Labels[cleanupOwnerLabel] != s.owner || c.Config.Labels[cleanupRoleLabel] != s.role {
		return container.InspectResponse{}, errors.New("cleanup sandbox identity mismatch")
	}
	return c, nil
}

func startCleanupSandbox(t *testing.T, ctx context.Context, cli *client.Client, imageID, owner, role string) *cleanupSandbox {
	t.Helper()
	s := &cleanupSandbox{cli: cli, imageID: imageID, name: "cleanup-" + owner + "-" + role, owner: owner, role: role}
	// A create response may be lost after the daemon has named the container.
	// Resolve only that name and delete only its verified full ID.
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := s.inspect(cleanup)
		if err != nil {
			t.Errorf("cannot verify %s for cleanup: %v", role, err)
			return
		}
		if _, err := cli.ContainerRemove(cleanup, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			t.Errorf("remove %s: %v", role, err)
			return
		}
		if _, err := cli.ContainerInspect(cleanup, c.ID, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
			t.Errorf("cannot confirm removal of %s: %v", role, err)
		}
	})
	pids := int64(32)
	r, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   s.name,
		Config: &container.Config{Image: imageID, User: cleanupUser, Cmd: []string{"sleep", "180"}, Labels: map[string]string{cleanupOwnerLabel: owner, cleanupRoleLabel: role}},
		HostConfig: &container.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges"},
			Resources: container.Resources{Memory: 64 << 20, PidsLimit: &pids},
			Tmpfs:     map[string]string{"/secrets": "rw,noexec,nosuid,nodev,size=1048576,uid=1001,gid=1001,mode=0700"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !cleanupFullID.MatchString(r.ID) {
		t.Fatal("invalid container ID")
	}
	s.id = r.ID
	if _, err := s.inspect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, s.id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	s.shell(t, ctx, `umask 077; mkdir -p /secrets/writer/run-1; cd /secrets/writer/run-1; printf %s "retired-$1" > GH_TOKEN; printf %s "$1" > VALID`)
	return s
}

func (s *cleanupSandbox) start(ctx context.Context, cmd []string) (*cleanupInvocation, error) {
	if !cleanupFullID.MatchString(s.id) {
		return nil, errors.New("missing confirmed container ID")
	}
	if _, err := s.inspect(ctx); err != nil {
		return nil, err
	}
	// Keep identity failures distinct from the removal script's exit 1.
	args := []string{"sh", "-ec", `test "$(id -u):$(id -g)" = 1001:1001 || exit 125; exec "$@"`, "guard"}
	ex, err := s.cli.ExecCreate(ctx, s.id, client.ExecCreateOptions{User: cleanupUser, Cmd: append(args, cmd...)})
	if err != nil {
		return nil, err
	}
	if !cleanupFullID.MatchString(ex.ID) {
		return nil, errors.New("invalid exec ID")
	}
	if _, err := s.cli.ExecStart(ctx, ex.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return nil, err
	}
	return &cleanupInvocation{cli: s.cli, containerID: s.id, id: ex.ID}, nil
}

func (s *cleanupSandbox) shell(t *testing.T, ctx context.Context, script string) {
	t.Helper()
	ex, err := s.start(ctx, []string{"sh", "-ec", script, "fixture", s.id})
	if err != nil {
		t.Fatal(err)
	}
	if code, err := provider.WaitExecExit(ctx, ex, ex.id, 5*time.Second); err != nil || code != 0 {
		t.Fatalf("%s fixture exit %d: %v", s.role, code, err)
	}
}

// Only the production cleanup path uses this adapter. Fixture commands do
// not contribute to its history of observed terminal exit codes.
type cleanupDockerExec struct {
	provider.ContainerProvider
	target  *cleanupSandbox
	mu      sync.Mutex
	current *cleanupInvocation
	starts  int
	exits   []int
}

func (c *cleanupDockerExec) CrewContainerName(id, slug string) string {
	if id == "crew-rec" && slug == "recrew" {
		return c.target.id
	}
	return ""
}

func (c *cleanupDockerExec) ContainerStatus(ctx context.Context, id string) (*provider.ContainerStatus, error) {
	if id != c.target.id {
		return nil, errors.New("unexpected status target")
	}
	r, err := c.target.inspect(ctx)
	if err != nil {
		return nil, err
	}
	if r.State == nil {
		return nil, errors.New("missing container state")
	}
	return &provider.ContainerStatus{State: string(r.State.Status)}, nil
}

func (c *cleanupDockerExec) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.starts++
	if c.current != nil || cfg.ContainerID != c.target.id || cfg.User != cleanupUser ||
		cfg.AllowPrivileged || len(cfg.Cmd) != 3 || cfg.Cmd[0] != "sh" || cfg.Cmd[1] != "-c" {
		return nil, errors.New("unexpected credential cleanup exec")
	}
	ex, err := c.target.start(ctx, cfg.Cmd)
	if err != nil {
		return nil, err
	}
	c.current = ex
	return &provider.ExecResult{ExecID: ex.id}, nil
}

func (c *cleanupDockerExec) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil {
		return false, -1, errors.New("no active cleanup exec")
	}
	running, code, err := c.current.ExecInspect(ctx, id)
	if !running && err == nil {
		c.exits = append(c.exits, code)
		c.current = nil
	}
	return running, code, err
}

func (c *cleanupDockerExec) check(t *testing.T, want ...int) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.starts != len(want) || c.current != nil || !slices.Equal(c.exits, want) {
		t.Fatalf("cleanup starts %d, exits %v, want %v", c.starts, c.exits, want)
	}
}

func TestCrewCredentialRemovalGateDockerReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cli := cleanupEngine(t, ctx)
	// Resolve the exact digest already pulled by the managed job. No registry fallback.
	image, inspectErr := cli.ImageInspect(ctx, cleanupImage)
	if inspectErr != nil || image.Os != "linux" || image.Architecture != "amd64" ||
		!strings.HasPrefix(image.ID, "sha256:") || !cleanupFullID.MatchString(strings.TrimPrefix(image.ID, "sha256:")) {
		t.Fatalf("requires the pinned local linux/amd64 Alpine image: %v", inspectErr)
	}
	owner := strings.ToLower(rand.Text())
	target := startCleanupSandbox(t, ctx, cli, image.ID, owner, "target")
	foreign := startCleanupSandbox(t, ctx, cli, image.ID, owner, "foreign")
	if target.id == foreign.id {
		t.Fatal("reused container")
	}
	verify := func(removed bool) {
		t.Helper()
		for _, s := range []*cleanupSandbox{target, foreign} {
			check := `printf %s "retired-$1" | cmp - GH_TOKEN`
			if removed && s == target {
				check = `test ! -e GH_TOKEN; test ! -L GH_TOKEN`
			}
			s.shell(t, ctx, `cd /secrets/writer/run-1; printf %s "$1" | cmp - VALID; `+check)
		}
	}
	verify(false)
	// Deny unlink in the parent directory without changing the file itself.
	target.shell(t, ctx, `cd /secrets/writer/run-1; chmod 0500 .; test ! -w .`)
	db := setupTestDB(t)
	ws, cred, user := seedDeletableCred(t, db)
	execOrFatal(t, db, `INSERT INTO credentials (id,workspace_id,name,encrypted_value,type,provider,scope,status,created_by,created_at,updated_at)
 VALUES ('valid-rec',?,'valid','x','SECRET','GITHUB','WORKSPACE','ACTIVE',?,datetime('now'),datetime('now'))`, ws, user)
	execOrFatal(t, db, `INSERT INTO agent_credentials (id,agent_id,credential_id,env_var_name,priority) VALUES ('ac-valid','agent-rec','valid-rec','VALID',1)`)
	other := secretFilesFor("foreign-rec", "GH_TOKEN")
	other.targets[0].crewID, other.targets[0].crewSlug = "crew-foreign", "foreign"
	if err := recordCredentialRemovals(ctx, db, nil, ws, other, nil); err != nil {
		t.Fatal(err)
	}
	type item struct{ id, files, created string }
	read := func(credential, crew string) item {
		t.Helper()
		var row item
		if err := db.QueryRowContext(ctx, `SELECT id,files,created_at FROM credential_file_cleanups
 WHERE credential_id=? AND crew_id=? AND workspace_id=?`, credential, crew, ws).Scan(&row.id, &row.files, &row.created); err != nil {
			t.Fatal(err)
		}
		return row
	}
	foreignRow := read("foreign-rec", "crew-foreign")
	ctr := &cleanupDockerExec{target: target}
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)
	wantUnfinished(t, deleteCredential(t, h, ws, user, cred))
	ctr.check(t, 1)
	pending := read(cred, "crew-rec")
	checkState := func(remaining int) {
		t.Helper()
		if pendingCleanups(t, db, "foreign-rec") != 1 || read("foreign-rec", "crew-foreign") != foreignRow {
			t.Fatal("unrelated pending cleanup changed")
		}
		if pendingCleanups(t, db, cred) != remaining || (remaining == 1 && read(cred, "crew-rec") != pending) {
			t.Fatal("unexpected pending cleanup")
		}
		var deleted, active int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM credentials c WHERE id=? AND workspace_id=? AND deleted_at IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM agent_credentials a WHERE a.credential_id=c.id)`, cred, ws).Scan(&deleted); err != nil || deleted != 1 {
			t.Fatalf("soft deletion or unlink missing: %v", err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM agent_credentials a JOIN credentials c ON c.id=a.credential_id
 WHERE a.agent_id='agent-rec' AND a.env_var_name='VALID' AND c.id='valid-rec' AND c.status='ACTIVE' AND c.deleted_at IS NULL`).Scan(&active); err != nil || active != 1 {
			t.Fatalf("valid slot changed: %v", err)
		}
		verify(remaining == 0)
	}
	checkState(1)
	var path string
	if err := db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil || path == "" {
		t.Fatalf("database path: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkState(1)
	gate := CrewCredentialRemovalGate(db, ctr, newTestLogger())
	if err := gate(ctx, "crew-rec", target.id); !errors.Is(err, errCredCleanupUnfinished) {
		t.Fatalf("expected refusal after reopen, got %v", err)
	}
	ctr.check(t, 1, 1)
	checkState(1)
	target.shell(t, ctx, `cd /secrets/writer/run-1; chmod 0700 .; test -w .`)
	// A second successful gate call must perform no additional cleanup.
	for range 2 {
		if err := gate(ctx, "crew-rec", target.id); err != nil {
			t.Fatal(err)
		}
		ctr.check(t, 1, 1, 0)
		checkState(0)
	}
}
