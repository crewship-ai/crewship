package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	// The lifetime keeper runs as trusted UID 1002. Agent execs use UID 1001
	// and cannot stop it to defeat the normal expiry. This qualification
	// profile trusts the image's /bin/sleep and, on Podman, its /bin/sh,
	// stat, find, mkdir and cat. It provides no protection against hostile
	// images or recovery guarantees after a controller crash.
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
	podman, err := dockerutil.DetectPodman(ctx, p.client)
	if err != nil {
		return provider.SandboxRef{}, sandboxDenied("ServerVersion.Components")
	}
	if podman {
		env = privateSandboxEnv(env)
	}
	created, err := dockerutil.CreateContainer(ctx, p.client, client.ContainerCreateOptions{
		Name:       name,
		Config:     &container.Config{Image: spec.ImageID, User: "1002:1002", Entrypoint: []string{"/bin/sleep"}, Cmd: []string{strconv.FormatInt(int64((spec.Lifetime+time.Second-1)/time.Second), 10)}, Env: env, WorkingDir: "/tmp", Healthcheck: &container.HealthConfig{Test: []string{"NONE"}}, Labels: map[string]string{resourcelifecycle.InstanceLabel: p.cfg.InstanceID, sandboxInstanceLabel: spec.ID, sandboxKindLabel: "offline-v1", sandboxAttemptLabel: attempt}},
		HostConfig: &container.HostConfig{NetworkMode: "none", IpcMode: "private", CgroupnsMode: "private", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, Init: &init, Resources: container.Resources{Memory: spec.MemoryBytes, MemorySwap: spec.MemoryBytes, NanoCPUs: spec.NanoCPUs, PidsLimit: &pids}, Tmpfs: map[string]string{provider.SandboxHome: sandboxHomeOptions(podman), "/tmp": sandboxTmpOptions}},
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
	// Do not hand out a reference until the keeper has passed the live audit.
	accepted := false
	defer func() {
		if accepted {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.RemoveSandbox(cleanup, ref); err != nil {
			p.logger.Warn("offline sandbox failure", "phase", "cleanup", "field", "RemoveSandbox")
		}
	}()
	createdState, err := p.ownedSandbox(ctx, ref)
	if err != nil {
		return provider.SandboxRef{}, &provider.SandboxError{Phase: "inspect", Field: "ContainerInspect", Err: err}
	}
	if err := auditOfflineSandbox(createdState, podman); err != nil {
		return provider.SandboxRef{}, err
	}
	if podman && !sandboxContainerID(createdState, ref.RuntimeID) {
		return provider.SandboxRef{}, sandboxDenied("Id")
	}
	if _, err = p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return provider.SandboxRef{}, &provider.SandboxError{Phase: "start", Field: "ContainerStart", Err: err}
	}
	if podman {
		if err := p.auditRunningSandbox(ctx, ref, true); err != nil {
			return provider.SandboxRef{}, err
		}

		if err := p.initializePodmanSandbox(ctx, ref); err != nil {
			return provider.SandboxRef{}, err
		}
	}
	accepted = true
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
	podman, err := dockerutil.DetectPodman(ctx, p.client)
	if err != nil {
		return provider.SandboxExecResult{}, sandboxDenied("ServerVersion.Components")
	}
	if err := p.auditRunningSandbox(ctx, ref, podman); err != nil {
		return provider.SandboxExecResult{}, err
	}
	if !podman {
		return p.runSandboxCommand(ctx, ref, spec, provider.SandboxHome)
	}
	spec.Env = privateSandboxEnv(spec.Env)
	spec.Command = guardedPodmanCommand(spec.Command)
	spec.OutputLimit += len(execProofMarker)
	result, err := p.runSandboxCommand(ctx, ref, spec, privateSandboxHome)
	if err != nil {
		return provider.SandboxExecResult{}, err
	}
	return checkedPodmanResult(result)
}

// read is a shell builtin, so /proc/self describes the very process that
// execs the CLI. Keep argv out of the script. Neither an inherited environment
// variable nor duplicate fields can satisfy a missing kernel field.
const podmanExecProof = `seen=:
count=0
while read -r field a b c d rest; do
  case "$field" in
    CapInh:|CapPrm:|CapEff:|CapBnd:|CapAmb:)
      [ "$a" = 0000000000000000 ] && [ -z "$b" ] || exit 125 ;;
    NoNewPrivs:)
      [ "$a" = 1 ] && [ -z "$b" ] || exit 125 ;;
    Uid:|Gid:)
      [ "$a:$b:$c:$d" = 1001:1001:1001:1001 ] && [ -z "$rest" ] || exit 125 ;;
    *) continue ;;
  esac
  case "$seen" in *":$field"*) exit 125 ;; esac
  seen=$seen$field
  count=$((count+1))
done < /proc/self/status || exit 125
[ "$count" = 8 ] || exit 125
`

// A CLI may itself exit 125. Frame a successful check on the same stream
// as both tool outputs and remove the marker before returning any bytes.
const execProofMarker = "crewship-checked:"
const podmanExecTail = `exec 2>&1
printf '%s' '` + execProofMarker + `' || exit 125
exec "$@"`

func guardedPodmanCommand(argv []string) []string {
	return append([]string{"/bin/sh", "-c", podmanExecProof + checkPodmanHome + podmanExecTail, "crewship-check"}, argv...)
}

func checkedPodmanResult(result provider.SandboxExecResult) (provider.SandboxExecResult, error) {
	output, ok := strings.CutPrefix(result.Output, execProofMarker)
	if !ok {
		return provider.SandboxExecResult{}, sandboxDenied("ExecProcessProof")
	}
	result.Output = output
	return result, nil
}

const privateSandboxHome = provider.SandboxHome + "/private"

func privateSandboxEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		if key == "HOME" {
			continue
		}
		if strings.HasPrefix(key, "MISE_") && strings.HasPrefix(value, provider.SandboxHome+"/") {
			kv = key + "=" + privateSandboxHome + strings.TrimPrefix(value, provider.SandboxHome)
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+privateSandboxHome)
}

// The two tmpfs mounts may have been populated by Podman's tmpcopyup.
// Check both before creating anything, including hidden files and symlinks.
// The image supplies the same trusted base utilities as the lifetime keeper.
const initializePodmanHome = `for root in . /tmp; do
  first=$(/usr/bin/find "$root" -mindepth 1 -maxdepth 1 -print -quit)
  [ -z "$first" ]
done
umask 077
/bin/mkdir -m 0700 "$HOME"
`
const checkPodmanHome = `[ -d "$HOME" ] && [ ! -L "$HOME" ] || exit 125
[ "$(/usr/bin/stat -c '%u:%g:%a' "$HOME")" = 1001:1001:700 ] || exit 125
`

func (p *Provider) initializePodmanSandbox(ctx context.Context, ref provider.SandboxRef) error {
	script := initializePodmanHome + checkPodmanHome + "exec /bin/cat /proc/self/status"
	result, err := p.runSandboxCommand(ctx, ref, provider.SandboxExec{
		Command: []string{"/bin/sh", "-ec", script}, Env: privateSandboxEnv(nil), Timeout: 10 * time.Second, OutputLimit: 65536,
	}, provider.SandboxHome)
	if err != nil {
		return sandboxDenied("ExecStatus")
	}
	if result.ExitCode != 0 {
		return sandboxDenied("ExecHome")
	}
	if err := auditKernelStatus([]byte(result.Output)); err != nil {
		return err
	}
	for _, key := range []string{"Uid", "Gid"} {
		found := false
		for line := range strings.SplitSeq(result.Output, "\n") {
			value, ok := strings.CutPrefix(line, key+":")
			if !ok {
				continue
			}
			if found || !slices.Equal(strings.Fields(value), []string{"1001", "1001", "1001", "1001"}) {
				return sandboxDenied(key)
			}
			found = true
		}
		if !found {
			return sandboxDenied(key)
		}
	}
	return nil
}

func (p *Provider) runSandboxCommand(ctx context.Context, ref provider.SandboxRef, spec provider.SandboxExec, dir string) (provider.SandboxExecResult, error) {
	ctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	created, err := p.client.ExecCreate(ctx, ref.RuntimeID, client.ExecCreateOptions{Cmd: spec.Command, Env: spec.Env, User: "1001:1001", WorkingDir: dir, AttachStdout: true, AttachStderr: true})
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

func sandboxContainerID(c container.InspectResponse, id string) bool {
	return c.ID == id && len(id) == 64 && dockerutil.ConfigImageID(id) != ""
}

// Podman can return null capability lists even for a running keeper.
// Inspect on both sides of the kernel read to reject stale PIDs and restarts.
func (p *Provider) auditRunningSandbox(ctx context.Context, ref provider.SandboxRef, podman bool) error {
	c, err := p.ownedSandbox(ctx, ref)
	if err != nil {
		return &provider.SandboxError{Phase: "inspect", Field: "ContainerInspect", Err: err}
	}
	if c.State == nil || !c.State.Running {
		return sandboxDenied("State.Running")
	}
	if err := auditOfflineSandbox(c, podman); err != nil {
		return err
	}
	if !podman {
		return nil
	}
	if !sandboxContainerID(c, ref.RuntimeID) {
		return sandboxDenied("Id")
	}
	started, err := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	if err != nil || started.IsZero() {
		return sandboxDenied("State.StartedAt")
	}
	pid := c.State.Pid
	if pid <= 0 {
		return sandboxDenied("State.Pid")
	}
	read := p.sandboxProcessStatus
	if read == nil {
		read = p.localPodmanStatus
	}
	status, err := read(ctx, c.ID, pid)
	if err != nil {
		return err
	}
	if err := auditKernelStatus(status); err != nil {
		return err
	}
	after, err := p.ownedSandbox(ctx, ref)
	if err != nil {
		return &provider.SandboxError{Phase: "inspect", Field: "ContainerInspect", Err: err}
	}
	if after.ID != c.ID {
		return sandboxDenied("Id")
	}
	if after.State == nil || !after.State.Running {
		return sandboxDenied("State.Running")
	}
	if after.State.Pid != pid {
		return sandboxDenied("State.Pid")
	}
	if after.State.StartedAt != c.State.StartedAt {
		return sandboxDenied("State.StartedAt")
	}
	return auditOfflineSandbox(after, true)
}

// A Unix socket can be forwarded. Authenticate the service that actually
// answers inspect before interpreting its PID in the server's /proc.
func (p *Provider) localPodmanStatus(ctx context.Context, id string, pid int) ([]byte, error) {
	local, err := dockerutil.NewLocalPodmanClient(p.client, nil)
	if err != nil {
		return nil, sandboxDenied("LocalPodman")
	}
	defer local.Close()
	result, err := local.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, sandboxDenied("LocalPodman.ContainerInspect")
	}
	c := result.Container
	if c.ID != id || c.State == nil || !c.State.Running || c.State.Pid != pid {
		return nil, sandboxDenied("LocalPodman.State.Pid")
	}
	return readKeeperStatus(pid)
}

func auditKernelStatus(status []byte) error {
	required := []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs"}
	seen := make(map[string]bool, len(required))
	for line := range strings.SplitSeq(string(status), "\n") {
		field, value, ok := strings.Cut(line, ":")
		if !ok || !slices.Contains(required, field) {
			continue
		}
		want := "0000000000000000"
		if field == "NoNewPrivs" {
			want = "1"
		}
		if seen[field] || strings.TrimSpace(value) != want {
			return sandboxDenied(field)
		}
		seen[field] = true
	}
	for _, field := range required {
		if !seen[field] {
			return sandboxDenied(field)
		}
	}
	return nil
}

func auditOfflineSandbox(c container.InspectResponse, podman bool) error {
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
	case len(h.Tmpfs) != 2 || !sandboxTmpfsMatches(h.Tmpfs[provider.SandboxHome], sandboxHomeOptions(podman), podman) || !sandboxTmpfsMatches(h.Tmpfs["/tmp"], sandboxTmpOptions, podman):
		return sandboxDenied("Tmpfs")
	}
	return nil
}

// Podman rejects uid/gid tmpfs options. A sticky writable home is private
// to this disposable offline container: only the keeper (1002) and the CLI
// (1001) run here. The CLI must be able to create its own files.
func sandboxHomeOptions(podman bool) string {
	if podman {
		return "rw,nosuid,nodev,size=67108864,mode=1777"
	}
	return "rw,nosuid,nodev,size=67108864,uid=1001,gid=1001,mode=0700"
}

const sandboxTmpOptions = "rw,nosuid,nodev,noexec,size=16777216,mode=1777"

// Only Podman adds these two OCI mount defaults. Reject duplicates,
// conflicting options and any other additions.
func sandboxTmpfsMatches(got, want string, podman bool) bool {
	if !podman {
		return got == want
	}
	a, b := strings.Split(got, ","), strings.Split(want, ",")
	if len(a) == len(b)+2 {
		b = append(b, "rprivate", "tmpcopyup")
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
