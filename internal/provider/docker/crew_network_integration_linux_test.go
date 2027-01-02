//go:build linux

package docker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// TestCrewNetworkIsolationIntegration is #2240's acceptance against a real
// daemon: two crews on their own networks cannot reach each other or be
// reached from a crew on the shared network, and each resolves its own
// `pg` service alias. Skips when Docker is unavailable.
func TestCrewNetworkIsolationIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	tmp, err := os.MkdirTemp("", "crewship-crewnet-it-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	sidecarPath := filepath.Join(tmp, "crewship-sidecar")
	entrypointPath := filepath.Join(tmp, "entrypoint.sh")
	if err := os.WriteFile(sidecarPath, []byte("\x7fELF placeholder - never exec'd by this test"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entrypointPath, []byte("#!/bin/sh\nexec sleep infinity\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shared := networkTestID("crewnet-it")
	p, err := New(ctx, Config{
		ContainerPrefix:   shared,
		RuntimeImage:      alpineTestImage(),
		DefaultRuntime:    "runc",
		Network:           shared,
		OutputBasePath:    tmp,
		SidecarBinaryPath: sidecarPath,
		EntrypointPath:    entrypointPath,
		CrewNetworkCrews:  []string{"net-a", "net-b"},
		CrewNetworkPool:   "10.239.248.0/24",
	}, nil)
	if err != nil {
		// SKIP-WAIVER(#2240): needs a live Docker daemon to create real
		// bridges; same guard as TestResilienceNetworkRecreate.
		t.Skipf("Docker not available: %v", err)
	}
	defer p.Close()
	pullAlpineForTest(ctx, t, p)
	// Registered first so it runs last: the shared network can only go once
	// every container on it has been removed by the deferred crew teardowns.
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), shared, client.NetworkRemoveOptions{}) }()

	svc := func(tag string) []provider.CrewService {
		return []provider.CrewService{{Name: "pg", Image: "alpine:3", ResolvedImage: alpineTestID(), Command: []string{"nc", "-lk", "-p", "5432", "-e", "echo", tag}}}
	}
	crews := []provider.CrewConfig{
		{ID: "crewnet-a-001", Slug: "net-a", MemoryMB: 128, CPUs: 0.25, Services: svc("crew-a")},
		{ID: "crewnet-b-001", Slug: "net-b", MemoryMB: 128, CPUs: 0.25, Services: svc("crew-b")},
		{ID: "crewnet-c-001", Slug: "net-c", MemoryMB: 128, CPUs: 0.25},
	}
	ids := map[string]string{}
	for _, c := range crews {
		cid, err := p.EnsureCrewRuntime(ctx, c)
		if err != nil {
			t.Fatalf("EnsureCrewRuntime %s: %v", c.Slug, err)
		}
		ids[c.Slug] = cid
		defer func(c provider.CrewConfig, cid string) {
			bg := context.Background()
			_ = p.RemoveCrewServices(bg, c.ID, c.Slug)
			_ = p.RemoveCrewRuntime(bg, cid)
			if c.Slug != "net-c" {
				_, _ = p.client.NetworkRemove(bg, p.crewNetworkName(c.ID), client.NetworkRemoveOptions{})
			}
		}(c, cid)
		if len(c.Services) > 0 {
			if _, err := p.EnsureCrewServices(ctx, c); err != nil {
				t.Fatalf("EnsureCrewServices %s: %v", c.Slug, err)
			}
		}
	}
	ip := map[string]string{}
	for _, c := range crews {
		got, err := p.ContainerIP(ctx, ids[c.Slug], p.crewNetworkFor(c.ID, c.Slug))
		if err != nil {
			t.Fatalf("ContainerIP %s on its network: %v", c.Slug, err)
		}
		ip[c.Slug] = got
	}
	for _, slug := range []string{"net-a", "net-b"} {
		if !strings.HasPrefix(ip[slug], "10.239.248.") {
			t.Fatalf("%s got %s, want an address from the crew-network pool", slug, ip[slug])
		}
	}

	// A listener on every runtime so reachability is about the network,
	// not about a closed port.
	for _, cid := range ids {
		crewNetExec(ctx, t, p, cid, true, "sh", "-c", "nc -lk -p 7000 -e echo here")
	}
	reach := func(from, toIP string) bool {
		out, _ := crewNetExec(ctx, t, p, ids[from], false, "sh", "-c", "nc -w 2 "+toIP+" 7000 </dev/null")
		return strings.Contains(out, "here")
	}
	if !reach("net-a", ip["net-a"]) {
		t.Fatal("setup: a crew must reach its own listener")
	}
	for _, pair := range [][2]string{{"net-a", "net-b"}, {"net-b", "net-a"}, {"net-c", "net-a"}, {"net-a", "net-c"}} {
		if reach(pair[0], ip[pair[1]]) {
			t.Fatalf("%s reached %s across crew networks", pair[0], pair[1])
		}
	}
	for slug, want := range map[string]string{"net-a": "crew-a", "net-b": "crew-b"} {
		out, _ := crewNetExec(ctx, t, p, ids[slug], false, "sh", "-c", "nc -w 2 pg 5432 </dev/null")
		if strings.TrimSpace(out) != want {
			t.Fatalf("%s resolved its pg service to %q, want %q", slug, strings.TrimSpace(out), want)
		}
	}
	// On the shared network the name could lead to any crew's service. On a
	// crew's own it must lead to its own or nowhere, also when the crew has no
	// such service or it is stopped. Asked repeatedly: Docker's DNS answers
	// several containers with one alias in turn.
	bare := provider.CrewConfig{ID: "crewnet-d-001", Slug: "net-d", MemoryMB: 128, CPUs: 0.25}
	p.cfg.CrewNetworkCrews = append(p.cfg.CrewNetworkCrews, bare.Slug)
	bareID, err := p.EnsureCrewRuntime(ctx, bare)
	if err != nil {
		t.Fatalf("EnsureCrewRuntime %s: %v", bare.Slug, err)
	}
	ids[bare.Slug] = bareID
	defer func() {
		_ = p.RemoveCrewRuntime(context.Background(), bareID)
		_, _ = p.client.NetworkRemove(context.Background(), p.crewNetworkName(bare.ID), client.NetworkRemoveOptions{})
	}()
	if err := p.RemoveCrewServices(ctx, crews[0].ID, crews[0].Slug); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"net-a", "net-d"} {
		for range 6 {
			if out, _ := crewNetExec(ctx, t, p, ids[slug], false, "sh", "-c", "nc -w 1 pg 5432 </dev/null"); strings.Contains(out, "crew-") {
				t.Fatalf("%s has no pg service, but the name led to %q", slug, strings.TrimSpace(out))
			}
		}
	}
}

// crewNetExec runs cmd in a container as root (test containers, not agents)
// and returns its stdout; detach starts it in the background.
func crewNetExec(ctx context.Context, t *testing.T, p *Provider, cid string, detach bool, cmd ...string) (string, int) {
	t.Helper()
	ex, err := p.client.ExecCreate(ctx, cid, client.ExecCreateOptions{Cmd: cmd, User: "0", AttachStdout: !detach, AttachStderr: !detach})
	if err != nil {
		t.Fatalf("exec create: %v", err)
	}
	if detach {
		if _, err := p.client.ExecStart(ctx, ex.ID, client.ExecStartOptions{Detach: true}); err != nil {
			t.Fatalf("exec start: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		return "", 0
	}
	att, err := p.client.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		t.Fatalf("exec attach: %v", err)
	}
	defer att.Close()
	var out, errb bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &errb, att.Reader)
	code, _, _ := p.waitExecExit(ctx, ex.ID, 50)
	return out.String(), code
}

// The cleanup runtime's side of #2240 against a real daemon: a crew network
// reports its ownership labels, refuses removal as in-use while a container
// is attached (never forced), and goes once the container is gone.
func TestCleanupRuntimeCrewNetworkIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, err := New(ctx, Config{ContainerPrefix: networkTestID("crewnet-rm"), RuntimeImage: alpineTestImage(), Network: "", InstanceID: "inst-it", CrewNetworkCrews: []string{"rm-crew"}, CrewNetworkPool: "10.239.249.0/24"}, nil)
	if err != nil {
		// SKIP-WAIVER(#2240): needs a live Docker daemon to create and remove
		// real bridges; same guard as TestResilienceNetworkRecreate.
		t.Skipf("Docker not available: %v", err)
	}
	defer p.Close()
	pullAlpineForTest(ctx, t, p)
	name, err := p.ensureCrewNetwork(ctx, "rm-crew-001", "rm-crew")
	if err != nil {
		t.Fatalf("ensureCrewNetwork: %v", err)
	}
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), name, client.NetworkRemoveOptions{}) }()
	created, err := p.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &container.Config{Image: alpineTestImage(), Cmd: []string{"sleep", "60"}},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(name)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = p.client.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true})
	}()
	if _, err := p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}

	rt := &cleanupRuntime{client: p.client}
	nets, err := rt.ListNetworks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found resourcelifecycle.Network
	for _, n := range nets {
		if n.CrewID == "rm-crew-001" {
			found = n
		}
	}
	if found.ID == "" || found.InstanceID != "inst-it" || found.Kind != resourcelifecycle.NetworkKind {
		t.Fatalf("crew network not reported with its ownership labels: %+v", found)
	}
	if err := rt.RemoveNetwork(ctx, found.ID); !errors.Is(err, resourcelifecycle.ErrNetworkInUse) {
		t.Fatalf("removing a network with an attached container: %v, want ErrNetworkInUse", err)
	}
	if _, err := p.client.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if err := rt.RemoveNetwork(ctx, found.ID); err != nil {
		t.Fatalf("removing the emptied network: %v", err)
	}
	if err := rt.RemoveNetwork(ctx, found.ID); !errors.Is(err, resourcelifecycle.ErrNotFound) {
		t.Fatalf("removing it again: %v, want ErrNotFound", err)
	}
}

// Codex review of #2767: a crew listed for its own network after its
// services exist must not end up split from its database. While the runtime
// still runs on the shared network the service stays there; once the
// runtime is recreated on the crew network the service is moved LIVE (same
// container, so image-declared anonymous volumes and data survive).
func TestCrewNetworkMovesExistingServiceWithRuntimeIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	tmp, err := os.MkdirTemp("", "crewship-crewnet-mv-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	sidecarPath := filepath.Join(tmp, "crewship-sidecar")
	entrypointPath := filepath.Join(tmp, "entrypoint.sh")
	if err := os.WriteFile(sidecarPath, []byte("\x7fELF placeholder - never exec'd by this test"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entrypointPath, []byte("#!/bin/sh\nexec sleep infinity\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shared := networkTestID("crewnet-mv")
	base := Config{
		ContainerPrefix: shared, RuntimeImage: alpineTestImage(), DefaultRuntime: "runc", Network: shared, OutputBasePath: tmp,
		SidecarBinaryPath: sidecarPath, EntrypointPath: entrypointPath, CrewNetworkPool: "10.239.250.0/24",
	}
	p, err := New(ctx, base, nil)
	if err != nil {
		// SKIP-WAIVER(#2240): needs a live Docker daemon to move a real
		// container between real bridges.
		t.Skipf("Docker not available: %v", err)
	}
	defer p.Close()
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), shared, client.NetworkRemoveOptions{}) }()
	pullAlpineForTest(ctx, t, p)
	crew := provider.CrewConfig{ID: "crewnet-mv-001", Slug: "mover", MemoryMB: 128, CPUs: 0.25,
		Services: []provider.CrewService{{Name: "pg", Image: "alpine:3", ResolvedImage: alpineTestID(), Command: []string{"nc", "-lk", "-p", "5432", "-e", "echo", "mine"}}}}
	defer func() {
		bg := context.Background()
		_ = p.RemoveCrewServices(bg, crew.ID, crew.Slug)
		if cid, _, _ := p.FindCrewContainer(bg, crew.ID, crew.Slug); cid != "" {
			_ = p.RemoveCrewRuntime(bg, cid)
		}
		_, _ = p.client.NetworkRemove(bg, p.crewNetworkName(crew.ID), client.NetworkRemoveOptions{})
	}()
	cid, err := p.EnsureCrewRuntime(ctx, crew)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := p.EnsureCrewServices(ctx, crew)
	if err != nil {
		t.Fatal(err)
	}
	svcID := ids["pg"]
	networksOf := func(id string) []string {
		insp, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for n := range insp.Container.NetworkSettings.Networks {
			out = append(out, n)
		}
		return out
	}
	resolvesOwn := func(runtime string) bool {
		out, _ := crewNetExec(ctx, t, p, runtime, false, "sh", "-c", "nc -w 2 pg 5432 </dev/null")
		return strings.TrimSpace(out) == "mine"
	}

	// Now listed. The runtime still runs on the shared network: the service
	// must stay with it.
	p.cfg.CrewNetworkCrews = []string{"mover"}
	if _, err := p.EnsureCrewServices(ctx, crew); err != nil {
		t.Fatal(err)
	}
	if nets := networksOf(svcID); len(nets) != 1 || nets[0] != shared {
		t.Fatalf("service moved away from a runtime still on the shared network: %v", nets)
	}
	// Recreate the runtime (stop, then ensure: the network is part of its
	// contract, so the stopped container is rebuilt on the crew network).
	if err := p.StopCrewRuntime(ctx, cid); err != nil {
		t.Fatal(err)
	}
	cid2, err := p.EnsureCrewRuntime(ctx, crew)
	if err != nil {
		t.Fatal(err)
	}
	// A detach that fails mid-move: the ensure errors (so the crew's work
	// does not start on an unconfirmed topology) and the service is rolled
	// back onto the old network only, not left on both.
	failed := false
	p.networkDisconnectHook = func(n string) error {
		if n == shared && !failed {
			failed = true
			return errors.New("injected detach failure")
		}
		return nil
	}
	if _, err := p.EnsureCrewServices(ctx, crew); err == nil {
		t.Fatal("a failed detach must fail EnsureCrewServices")
	}
	p.networkDisconnectHook = nil
	if nets := networksOf(svcID); len(nets) != 1 || nets[0] != shared {
		t.Fatalf("after a failed move the service must be back on the old network only, got %v", nets)
	}

	// On two old networks, the second detach fails after the first one
	// succeeded: the rollback re-attaches the first, so the service is back
	// on exactly both old networks (review of #2767).
	extra := shared + "-extra"
	if _, err := p.client.NetworkCreate(ctx, extra, client.NetworkCreateOptions{}); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), extra, client.NetworkRemoveOptions{}) }()
	if _, err := p.client.NetworkConnect(ctx, extra, client.NetworkConnectOptions{Container: svcID}); err != nil {
		t.Fatal(err)
	}
	detaches := 0
	p.networkDisconnectHook = func(n string) error {
		if n == shared || n == extra {
			detaches++
			if detaches == 2 {
				return errors.New("injected second detach failure")
			}
		}
		return nil
	}
	if _, err := p.EnsureCrewServices(ctx, crew); err == nil {
		t.Fatal("a failed second detach must fail EnsureCrewServices")
	}
	p.networkDisconnectHook = nil
	if nets := networksOf(svcID); len(nets) != 2 || !slices.Contains(nets, shared) || !slices.Contains(nets, extra) {
		t.Fatalf("after a failed two-network move the service must be back on both old networks, got %v", nets)
	}
	ids2, err := p.EnsureCrewServices(ctx, crew)
	if err != nil {
		t.Fatal(err)
	}
	if ids2["pg"] != svcID {
		t.Fatalf("service was recreated (%s -> %s); it must be moved live to keep its data", svcID, ids2["pg"])
	}
	if nets := networksOf(svcID); len(nets) != 1 || nets[0] != p.crewNetworkName(crew.ID) {
		t.Fatalf("service networks after the move: %v, want only %s", nets, p.crewNetworkName(crew.ID))
	}
	if nets := networksOf(cid2); len(nets) != 1 || nets[0] != p.crewNetworkName(crew.ID) {
		t.Fatalf("runtime networks after recreate: %v", nets)
	}
	if !resolvesOwn(cid2) {
		t.Fatal("recreated runtime does not reach its moved service")
	}
}

// Codex/agent review of #2767: a crew network is never less isolated than the
// instance network. The production compose file makes that one internal; a
// crew network created next to it must be internal too.
func TestCrewNetworkInheritsInternalIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	shared := networkTestID("crewnet-int")
	p, err := New(ctx, Config{ContainerPrefix: shared, RuntimeImage: alpineTestImage(), Network: "", InstanceID: "inst-int", CrewNetworkCrews: []string{"int-crew"}, CrewNetworkPool: "10.239.251.0/24"}, nil)
	if err != nil {
		// SKIP-WAIVER(#2240): needs a live Docker daemon to create real
		// bridges.
		t.Skipf("Docker not available: %v", err)
	}
	defer p.Close()
	if _, err := p.client.NetworkCreate(ctx, shared, client.NetworkCreateOptions{Driver: "bridge", Internal: true}); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), shared, client.NetworkRemoveOptions{}) }()
	p.cfg.Network = shared
	name, err := p.ensureCrewNetwork(ctx, "int-crew-001", "int-crew")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = p.client.NetworkRemove(context.Background(), name, client.NetworkRemoveOptions{}) }()
	insp, err := p.client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !insp.Network.Internal {
		t.Fatal("crew network next to an internal instance network must be internal")
	}
}

// Names must be unique across concurrent go test processes and worktrees.
// The provider's default prefix names real shared Docker resources.
func networkTestID(prefix string) string {
	return prefix + "-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func alpineTestID() string {
	return os.Getenv("CREWSHIP_TEST_ALPINE_ID")
}

func alpineTestImage() string {
	if id := alpineTestID(); id != "" {
		return id
	}
	return "alpine:3"
}

// Hosted Linux shards prepare the pinned image once. Local runs can pull it on demand.
func pullAlpineForTest(ctx context.Context, t *testing.T, p *Provider) {
	t.Helper()
	if expected := alpineTestID(); expected != "" {
		image, err := p.client.ImageInspect(ctx, "alpine:3")
		if err != nil {
			t.Fatalf("inspect preloaded Alpine: %v", err)
		}
		if image.ID != expected {
			t.Fatalf("preloaded Alpine changed: got %s, want %s", image.ID, expected)
		}
		return
	}
	const attempts = 4
	wait := 2 * time.Second
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = p.pullSidecarImage(ctx, "alpine:3"); err == nil {
			return
		}
		if attempt == attempts {
			break
		}
		t.Logf("pull alpine:3 (attempt %d of %d): %v", attempt, attempts, err)
		select {
		case <-ctx.Done():
			t.Fatalf("pull alpine:3: %v (deadline: %v)", err, ctx.Err())
		case <-time.After(wait):
		}
		wait *= 2
	}
	t.Fatalf("pull alpine:3: %v", err)
}
