package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

var _ provider.SandboxRuntime = (*Provider)(nil)
var sandboxIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,79}$`)
var sandboxImagePattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

const sandboxInstanceLabel = "crewship.sandbox-id"
const sandboxAttemptLabel = "crewship.sandbox-attempt"
const sandboxKindLabel = "crewship.sandbox-kind"

func (p *Provider) SandboxCapabilities() provider.SandboxCapabilities {
	return provider.SandboxCapabilities{Offline: p.cfg.InstanceID != "", MaxLifetime: 2 * time.Minute}
}

func (p *Provider) CreateSandbox(ctx context.Context, spec provider.SandboxSpec) (provider.SandboxRef, error) {
	if p.cfg.InstanceID == "" || !sandboxIDPattern.MatchString(spec.ID) || !sandboxImagePattern.MatchString(spec.ImageID) {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	if spec.Lifetime < time.Second || spec.Lifetime > 2*time.Minute {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	if len(spec.Mounts) != 0 {
		return provider.SandboxRef{}, provider.ErrSandboxUnsupported
	}
	if spec.MemoryBytes < 32<<20 || spec.MemoryBytes > 4<<30 || spec.NanoCPUs < 100_000_000 || spec.NanoCPUs > 4_000_000_000 || spec.PIDs < 8 || spec.PIDs > 512 {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	inspected, err := p.client.ImageInspect(ctx, spec.ImageID)
	if err != nil {
		return provider.SandboxRef{}, &provider.SandboxError{Phase: "inspect", Field: "ImageInspect", Err: err}
	}
	if dockerutil.ConfigImageID(inspected.ID) != spec.ImageID {
		return provider.SandboxRef{}, sandboxDenied("ImageID")
	}
	if len(inspected.Config.Volumes) != 0 {
		return provider.SandboxRef{}, sandboxDenied("Config.Volumes")
	}
	// The lifetime keeper runs as trusted UID 1002; agent execs use UID 1001
	// and cannot stop it to defeat the normal expiry. This profile assumes the
	// image supplies a working /bin/sleep; it is qualification, not hostile-image
	// admission or a controller-crash recovery contract.
	// Docker merges image ENV with create ENV. Explicitly clear inherited values;
	// only fixed execution settings and trusted per-exec toolchain paths follow.
	env := []string{}
	for _, kv := range inspected.Config.Env {
		key, _, ok := strings.Cut(kv, "=")
		if ok {
			env = append(env, key+"=")
		}
	}
	env = append(env, "HOME="+provider.SandboxHome, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "DISABLE_AUTOUPDATER=1")
	init := true
	pids := spec.PIDs
	name := fmt.Sprintf("crewship-sandbox-%x-%s", sha256.Sum256([]byte(p.cfg.InstanceID)), spec.ID)
	attempt := rand.Text()
	created, err := dockerutil.CreateContainer(ctx, p.client, client.ContainerCreateOptions{
		Name:       name,
		Config:     &container.Config{Image: spec.ImageID, User: "1002:1002", Entrypoint: []string{"/bin/sleep"}, Cmd: []string{strconv.FormatInt(int64((spec.Lifetime+time.Second-1)/time.Second), 10)}, Env: env, WorkingDir: "/tmp", Healthcheck: &container.HealthConfig{Test: []string{"NONE"}}, Labels: map[string]string{resourcelifecycle.InstanceLabel: p.cfg.InstanceID, sandboxInstanceLabel: spec.ID, sandboxKindLabel: "offline-v1", sandboxAttemptLabel: attempt}},
		HostConfig: &container.HostConfig{NetworkMode: "none", IpcMode: "private", CgroupnsMode: "private", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, Init: &init, Resources: container.Resources{Memory: spec.MemoryBytes, MemorySwap: spec.MemoryBytes, NanoCPUs: spec.NanoCPUs, PidsLimit: &pids}, Tmpfs: map[string]string{provider.SandboxHome: sandboxHomeOptions, "/tmp": sandboxTmpOptions}},
	})
	if err == nil && created.ID == "" {
		err = fmt.Errorf("daemon returned no sandbox ID")
	}
	if err != nil {
		if !cerrdefs.IsInvalidArgument(err) && !cerrdefs.IsConflict(err) && !cerrdefs.IsAlreadyExists(err) && !cerrdefs.IsNotFound(err) && !cerrdefs.IsPermissionDenied(err) && !cerrdefs.IsUnauthorized(err) {
			if cleanupErr := p.cleanupLostSandbox(spec, name, attempt); cleanupErr != nil {
				p.logger.Warn("offline sandbox failure", "phase", "cleanup", "field", "LostSandbox")
				return provider.SandboxRef{}, fmt.Errorf("%w (cleanup unconfirmed)", &provider.SandboxError{Phase: "create", Field: "ContainerCreate", Err: err})
			}
		}
		return provider.SandboxRef{}, &provider.SandboxError{Phase: "create", Field: "ContainerCreate", Err: err}
	}
	ref := provider.SandboxRef{ID: spec.ID, RuntimeID: created.ID, ImageID: spec.ImageID}
	createdState, auditErr := p.ownedSandbox(ctx, ref)
	if auditErr == nil {
		auditErr = p.auditSandbox(ctx, ref.RuntimeID, createdState)
	} else {
		auditErr = &provider.SandboxError{Phase: "inspect", Field: "ContainerInspect", Err: auditErr}
	}
	if auditErr != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if cleanupErr := p.RemoveSandbox(cleanup, ref); cleanupErr != nil {
			p.logger.Warn("offline sandbox failure", "phase", "cleanup", "field", "RemoveSandbox")
		}
		return provider.SandboxRef{}, auditErr
	}
	if _, err = p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if cleanupErr := p.RemoveSandbox(cleanup, ref); cleanupErr != nil {
			p.logger.Warn("offline sandbox failure", "phase", "cleanup", "field", "RemoveSandbox")
		}
		return provider.SandboxRef{}, &provider.SandboxError{Phase: "start", Field: "ContainerStart", Err: err}
	}
	return ref, nil
}

// A daemon may commit create even when the response never reaches us.
// The logical sandbox ID can be reused. Prove this attempt by its random
// label and remove only the immutable ID, never the reusable name.
func (p *Provider) cleanupLostSandbox(spec provider.SandboxSpec, name, attempt string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ref := provider.SandboxRef{ID: spec.ID, ImageID: spec.ImageID, RuntimeID: name}
	c, err := p.ownedSandbox(ctx, ref)
	// A canceled create can still be completing on the daemon.
	for delay := 50 * time.Millisecond; delay <= 400*time.Millisecond && cerrdefs.IsNotFound(err); delay *= 2 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		c, err = p.ownedSandbox(ctx, ref)
	}
	if err != nil || c.Config.Labels[sandboxAttemptLabel] != attempt || len(c.ID) != 64 || dockerutil.ConfigImageID(c.ID) == "" {
		return provider.ErrSandboxDenied
	}
	ref.RuntimeID = c.ID
	confirmed, err := p.ownedSandbox(ctx, ref)
	if err != nil || confirmed.ID != ref.RuntimeID || confirmed.Config.Labels[sandboxAttemptLabel] != attempt {
		return provider.ErrSandboxDenied
	}
	_, err = p.client.ContainerRemove(ctx, ref.RuntimeID, client.ContainerRemoveOptions{Force: true})
	return err
}

func (p *Provider) ownedSandbox(ctx context.Context, ref provider.SandboxRef) (container.InspectResponse, error) {
	if p.cfg.InstanceID == "" || !sandboxIDPattern.MatchString(ref.ID) || !sandboxImagePattern.MatchString(ref.ImageID) || ref.RuntimeID == "" {
		return container.InspectResponse{}, provider.ErrSandboxDenied
	}
	result, err := p.client.ContainerInspect(ctx, ref.RuntimeID, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, err
	}
	c := result.Container
	if c.Config == nil || c.Config.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID || c.Config.Labels[sandboxInstanceLabel] != ref.ID || c.Config.Labels[sandboxKindLabel] != "offline-v1" || dockerutil.ConfigImageID(c.Image) != ref.ImageID {
		return c, provider.ErrSandboxDenied
	}
	return c, nil
}

func (p *Provider) InspectSandbox(ctx context.Context, ref provider.SandboxRef) (provider.SandboxState, error) {
	c, err := p.ownedSandbox(ctx, ref)
	if err != nil {
		return provider.SandboxState{}, err
	}
	return provider.SandboxState{Running: c.State != nil && c.State.Running, ImageID: ref.ImageID}, nil
}
func (p *Provider) RemoveSandbox(ctx context.Context, ref provider.SandboxRef) error {
	if _, err := p.ownedSandbox(ctx, ref); err != nil {
		return err
	}
	_, err := p.client.ContainerRemove(ctx, ref.RuntimeID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	return err
}

type sandboxOutput struct {
	mu sync.Mutex
	bytes.Buffer
	limit int
}

func (b *sandboxOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) > b.limit-b.Len() {
		return 0, provider.ErrSandboxOutputLimit
	}
	return b.Buffer.Write(p)
}

func (p *Provider) ExecSandbox(ctx context.Context, ref provider.SandboxRef, spec provider.SandboxExec) (provider.SandboxExecResult, error) {
	if len(spec.Command) == 0 || spec.Timeout <= 0 || spec.Timeout > 30*time.Second || spec.OutputLimit < 1 || spec.OutputLimit > 65536 {
		return provider.SandboxExecResult{}, provider.ErrSandboxDenied
	}
	c, err := p.ownedSandbox(ctx, ref)
	if err != nil {
		return provider.SandboxExecResult{}, err
	}
	if c.State == nil || !c.State.Running {
		return provider.SandboxExecResult{}, provider.ErrSandboxDenied
	}

	if err := p.auditSandbox(ctx, ref.RuntimeID, c); err != nil {
		return provider.SandboxExecResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	created, err := p.client.ExecCreate(ctx, ref.RuntimeID, client.ExecCreateOptions{Cmd: spec.Command, Env: spec.Env, User: "1001:1001", WorkingDir: provider.SandboxHome, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return provider.SandboxExecResult{}, err
	}
	attached, err := p.client.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return provider.SandboxExecResult{}, err
	}
	defer attached.Close()
	output := &sandboxOutput{limit: spec.OutputLimit}
	done := make(chan error, 1)
	go func() { _, copyErr := stdcopy.StdCopy(output, output, attached.Reader); done <- copyErr }()
	select {
	case <-ctx.Done():
		attached.Close()
		<-done
		return provider.SandboxExecResult{}, ctx.Err()
	case err = <-done:
		if err != nil && err != io.EOF {
			return provider.SandboxExecResult{}, err
		}
	}
	inspected, err := p.client.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
	if err != nil {
		return provider.SandboxExecResult{}, err
	}
	if inspected.Running {
		return provider.SandboxExecResult{}, fmt.Errorf("sandbox exec stream closed before exit")
	}
	return provider.SandboxExecResult{Output: output.String(), ExitCode: inspected.ExitCode}, nil
}

func sandboxDenied(field string) error {
	return &provider.SandboxError{Phase: "audit", Field: field, Err: provider.ErrSandboxDenied}
}

// A socket name or the expanded drop list cannot identify an engine.
// Recheck the engine and the immutable container on every privileged decision.
func (p *Provider) auditSandbox(ctx context.Context, runtimeID string, c container.InspectResponse) error {
	podman, err := dockerutil.DetectPodman(ctx, p.client)
	if err != nil {
		return sandboxDenied("ServerVersion.Components")
	}
	if !podman {
		return auditOfflineSandbox(c)
	}
	if err := auditSandboxConfig(c, true); err != nil {
		return err
	}
	if c.ID != runtimeID || len(c.ID) != 64 || dockerutil.ConfigImageID(c.ID) == "" {
		return sandboxDenied("Id")
	}
	raw, err := p.libpodInspect(ctx, "containers", c.ID)
	if err != nil {
		return sandboxDenied("LibpodInspect")
	}
	var proof struct {
		ID                          string
		EffectiveCaps, BoundingCaps []string
	}
	if json.Unmarshal(raw, &proof) != nil || proof.ID != c.ID {
		return sandboxDenied("LibpodInspect.Id")
	}
	if proof.EffectiveCaps == nil || len(proof.EffectiveCaps) != 0 {
		return sandboxDenied("EffectiveCaps")
	}
	if proof.BoundingCaps == nil || len(proof.BoundingCaps) != 0 {
		return sandboxDenied("BoundingCaps")
	}
	return nil
}

func auditOfflineSandbox(c container.InspectResponse) error {
	return auditSandboxConfig(c, false)
}

func auditSandboxConfig(c container.InspectResponse, podman bool) error {
	h := c.HostConfig
	if c.Config == nil {
		return sandboxDenied("Config")
	}
	if h == nil {
		return sandboxDenied("HostConfig")
	}
	switch {
	case c.Config.User != "1002:1002":
		return sandboxDenied("User")
	case c.Config.Healthcheck == nil || !slices.Equal(c.Config.Healthcheck.Test, []string{"NONE"}):
		return sandboxDenied("Healthcheck")
	case h.Privileged:
		return sandboxDenied("Privileged")
	case !h.ReadonlyRootfs:
		return sandboxDenied("ReadonlyRootfs")
	case h.NetworkMode != "none":
		return sandboxDenied("NetworkMode")
	case h.IpcMode != "private":
		return sandboxDenied("IpcMode")
	case h.PidMode != "" && !(podman && h.PidMode == "private"):
		return sandboxDenied("PidMode")
	case h.UTSMode != "" && !(podman && h.UTSMode == "private"):
		return sandboxDenied("UTSMode")
	case h.CgroupnsMode != "private":
		return sandboxDenied("CgroupnsMode")
	case len(h.CapAdd) != 0:
		return sandboxDenied("CapAdd")
	case len(h.CapDrop) == 0 || (!podman && !slices.Contains(h.CapDrop, "ALL")):
		return sandboxDenied("CapDrop")
	case len(h.SecurityOpt) != 1 || (h.SecurityOpt[0] != "no-new-privileges" && h.SecurityOpt[0] != "no-new-privileges:true"):
		return sandboxDenied("SecurityOpt")
	case len(h.Binds) != 0:
		return sandboxDenied("Binds")
	case len(h.Mounts) != 0 || len(c.Mounts) != 0:
		return sandboxDenied("Mounts")
	case len(h.Devices) != 0:
		return sandboxDenied("Devices")
	case len(h.DeviceRequests) != 0:
		return sandboxDenied("DeviceRequests")
	case len(h.VolumesFrom) != 0:
		return sandboxDenied("VolumesFrom")
	case h.Memory < 32<<20 || h.Memory > 4<<30:
		return sandboxDenied("Memory")
	case h.MemorySwap != h.Memory:
		return sandboxDenied("MemorySwap")
	case h.NanoCPUs < 100_000_000 || h.NanoCPUs > 4_000_000_000:
		return sandboxDenied("NanoCPUs")
	case h.PidsLimit == nil || *h.PidsLimit < 8 || *h.PidsLimit > 512:
		return sandboxDenied("PidsLimit")
	case len(h.Tmpfs) != 2 || !sandboxTmpfsMatches(h.Tmpfs[provider.SandboxHome], sandboxHomeOptions, podman) || !sandboxTmpfsMatches(h.Tmpfs["/tmp"], sandboxTmpOptions, podman):
		return sandboxDenied("Tmpfs")
	}
	return nil
}

const sandboxHomeOptions = "rw,nosuid,nodev,size=67108864,uid=1001,gid=1001,mode=0700"
const sandboxTmpOptions = "rw,nosuid,nodev,noexec,size=16777216,mode=1777"

// Podman reconstructs tmpfs options from the OCI mount. Permit reordering
// only, keeping every flag, value and occurrence mandatory.
func sandboxTmpfsMatches(got, want string, podman bool) bool {
	if !podman {
		return got == want
	}
	a, b := strings.Split(got, ","), strings.Split(want, ",")
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
