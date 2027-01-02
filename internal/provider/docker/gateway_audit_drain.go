package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/mcpauditspool"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// MCP gateway audit drain (credentials PRD §13 D8).
//
// The sidecar spools every gateway audit record in its state directory on the
// crew container's /tmp, a tmpfs, until crewshipd acknowledges it. A container
// stop discards that tmpfs, and the container's PID 1 (`sleep infinity` under
// the init) does not pass SIGTERM on to the sidecar, so the sidecar cannot
// flush during a stop. Every path on which crewshipd itself stops or removes a
// RUNNING crew runtime therefore reads the spool out first, as the sidecar
// UID, and hands it to the sink, which stores it idempotently.
//
// Failure policy:
//
//   - Records were read but the sink could not store them (crewshipd's
//     database refused): a voluntary stop (user stop, idle stop, restart,
//     prune, sidecar or image refresh: stopCrewRuntime, RemoveCrewRuntime) is
//     refused with ErrGatewayAuditUndrained. The container keeps running, the
//     records stay in the spool, the sidecar keeps delivering them and the
//     caller retries the stop later. Nothing is lost.
//   - Forced paths (crash-loop recovery in forceTeardown, the egress fence
//     stopping an unfenced crew) proceed after a shorter budget: their reason
//     to stop outranks the audit backlog, and refusing would keep a broken or
//     unfenced container alive. The loss is logged and counted.
//   - The spool is larger than the drain reads (mcpauditspool.MaxSpoolBytes;
//     the sidecar compacts it to stay well below): a voluntary stop is refused
//     like a store failure, because the records are there and would be lost.
//     A forced path proceeds and counts it.
//   - The spool cannot be read at all (exec refused, container paused):
//     logged and counted, the stop proceeds. A container that already exited
//     (including one in restart backoff) has lost its tmpfs already. A
//     container whose exec fails cannot run the sidecar either; blocking its
//     stop would wedge the lifecycle on an unrecoverable container.
//
// The read bypasses guardFencedExec on purpose: it runs /bin/sh + /bin/cat as
// the sidecar UID with no network use, and the fence guard exists to keep
// agent work from starting unfenced. Both are named by absolute path and the
// exec pins PATH (dockerutil.ConfineExec): the container PATH starts with
// agent-writable directories, and a planted `sh` there would otherwise run as
// the sidecar UID and could forge the spool.

const (
	gatewayAuditDrainTimeout       = 15 * time.Second
	gatewayAuditDrainForcedTimeout = 5 * time.Second
	gatewayAuditSpoolMaxBytes      = mcpauditspool.MaxSpoolBytes
	// sidecarExecUser owns the spool (see startSidecar in internal/orchestrator).
	sidecarExecUser = "1002:1002"
)

// ErrGatewayAuditUndrained refuses a voluntary stop while records pending in
// the crew runtime's audit spool could not be stored.
var ErrGatewayAuditUndrained = errors.New("MCP gateway audit records pending in the crew runtime could not be stored")

// errGatewayAuditSpoolTooLarge is a spool past gatewayAuditSpoolMaxBytes.
var errGatewayAuditSpoolTooLarge = errors.New("audit spool exceeds the drain limit")

// gatewayAuditSpoolScript prints the spool when it exists, nothing when it
// does not, and exits 3 when the directory or file is not the sidecar's own:
// a spool the agent (UID 1001) could have planted is never read. $2 is the
// sidecar's default state directory (sidecar.DefaultRunStateDir).
const gatewayAuditSpoolScript = `d="${` + mcpauditspool.StateDirEnv + `:-$2}"
f="$d/$1"
[ -e "$f" ] || exit 0
[ -d "$d" ] && [ ! -L "$d" ] && [ -O "$d" ] && [ -f "$f" ] && [ ! -L "$f" ] && [ -O "$f" ] || exit 3
exec /bin/cat -- "$f"`

var _ provider.GatewayAuditDrainer = (*Provider)(nil)

// SetGatewayAuditSink installs the store for drained records and the
// sidecar's default state directory the spool lives in. Without a sink or a
// directory no drain is attempted.
func (p *Provider) SetGatewayAuditSink(sink provider.GatewayAuditSink, stateDir string) {
	p.gatewayAuditMu.Lock()
	if stateDir == "" {
		sink = nil
	}
	p.gatewayAuditSink = sink
	p.gatewayAuditStateDir = stateDir
	p.gatewayAuditMu.Unlock()
}

// GatewayAuditDrainFailures counts drains that could not read or store the
// spool since start.
func (p *Provider) GatewayAuditDrainFailures() int64 {
	return p.gatewayAuditDrainFailures.Load()
}

func (p *Provider) gatewayAuditSinkFn() provider.GatewayAuditSink {
	p.gatewayAuditMu.RLock()
	defer p.gatewayAuditMu.RUnlock()
	return p.gatewayAuditSink
}

// drainGatewayAudit reads the audit spool out of a running crew runtime and
// stores it through the sink. strict selects the voluntary-stop policy (see
// the file comment); only then can it return an error.
func (p *Provider) drainGatewayAudit(ctx context.Context, containerID string, strict bool) error {
	sink := p.gatewayAuditSinkFn()
	if sink == nil || containerID == "" {
		return nil
	}
	budget := gatewayAuditDrainTimeout
	if !strict {
		budget = gatewayAuditDrainForcedTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	inspected, err := p.client.ContainerInspect(dctx, containerID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		p.gatewayAuditDrainFailed(containerID, "", "inspect_failed", err)
		return nil
	}
	c := inspected.Container
	if c.Config == nil || c.Config.Labels[crewKindLabel] != crewRuntimeKind {
		return nil
	}
	crewID := c.Config.Labels[crewCrewIDLabel]
	if crewID == "" || (p.cfg.InstanceID != "" && c.Config.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID) ||
		!p.isCrewRuntimeName(c.Name, crewID) {
		return nil
	}
	if c.State == nil || !c.State.Running || c.State.Restarting {
		// Already exited (a restart backoff follows an exit): its tmpfs, and
		// any spool on it, went with the exit. Nothing left to read.
		return nil
	}
	if c.State.Paused {
		p.gatewayAuditDrainFailed(containerID, crewID, "paused", errors.New("a paused container cannot exec"))
		return nil
	}
	// A presence-only loader variable in the container env would make the
	// read exit 0 with nothing read, which looks like an empty spool: report
	// the drain as failed instead. Not a stop refusal: the crew could then
	// never be stopped to remove the variable.
	if err := dockerutil.CheckConfinedExecContainerEnv(c.Config.Env); err != nil {
		p.gatewayAuditDrainFailed(containerID, crewID, "loader_env", err)
		return nil
	}
	spool, err := p.readGatewayAuditSpool(dctx, c.ID, crewID)
	if errors.Is(err, errGatewayAuditSpoolTooLarge) {
		p.gatewayAuditDrainFailed(containerID, crewID, "too_large", err)
		if strict {
			return fmt.Errorf("%w (crew %s): %w", ErrGatewayAuditUndrained, crewID, err)
		}
		return nil
	}
	if err != nil {
		p.gatewayAuditDrainFailed(containerID, crewID, "read_failed", err)
		return nil
	}
	if len(bytes.TrimSpace(spool)) == 0 {
		return nil
	}
	if err := sink(dctx, crewID, spool); err != nil {
		p.gatewayAuditDrainFailed(containerID, crewID, "store_failed", err)
		if strict {
			return fmt.Errorf("%w (crew %s): %w", ErrGatewayAuditUndrained, crewID, err)
		}
	}
	return nil
}

func (p *Provider) gatewayAuditDrainFailed(containerID, crewID, reason string, err error) {
	p.gatewayAuditDrainFailures.Add(1)
	p.logger.Error("MCP gateway audit drain failed before stopping the crew runtime",
		"event", "mcp_gateway_audit_drain_failed", "reason", reason,
		"crew_id", crewID, "container_id", shortID(containerID), "error", err)
}

// readGatewayAuditSpool returns the raw spool file of crewID's sidecar.
func (p *Provider) readGatewayAuditSpool(ctx context.Context, containerID, crewID string) ([]byte, error) {
	p.gatewayAuditMu.RLock()
	stateDir := p.gatewayAuditStateDir
	p.gatewayAuditMu.RUnlock()
	cmd, env, err := dockerutil.ConfineExec(sidecarExecUser, []string{"/bin/sh", "-c", gatewayAuditSpoolScript, "sh", mcpauditspool.FileName(crewID), stateDir}, nil)
	if err != nil {
		return nil, err
	}
	created, err := p.client.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd:          cmd,
		Env:          env,
		User:         sidecarExecUser,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	attached, err := p.client.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	stdout := &cappedBuffer{max: gatewayAuditSpoolMaxBytes, overflow: errGatewayAuditSpoolTooLarge}
	stderr := &cappedBuffer{max: 4 << 10}
	done := make(chan error, 1)
	go func() {
		_, copyErr := stdcopy.StdCopy(stdout, stderr, attached.Reader)
		done <- copyErr
	}()
	select {
	case copyErr := <-done:
		attached.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("read spool: %w", copyErr)
		}
	case <-ctx.Done():
		attached.Close()
		<-done
		return nil, ctx.Err()
	}
	exitCode, running, err := p.waitExecExit(ctx, created.ID, 40)
	if err != nil {
		return nil, fmt.Errorf("exec inspect: %w", err)
	}
	if running {
		return nil, errors.New("spool read did not finish")
	}
	if exitCode != 0 {
		return nil, fmt.Errorf("spool read exited %d: %s", exitCode, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// cappedBuffer fails a write past max instead of growing without bound.
// The error wraps overflow when it is set.
type cappedBuffer struct {
	bytes.Buffer
	max      int
	overflow error
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		if b.overflow != nil {
			return 0, fmt.Errorf("%w: output exceeds %d bytes", b.overflow, b.max)
		}
		return 0, fmt.Errorf("output exceeds %d bytes", b.max)
	}
	return b.Buffer.Write(p)
}
