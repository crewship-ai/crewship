package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

// ErrHostCaptureUnconfirmed means only the controller observer was lost. The
// protected helper may still execute; callers must retain occupancy and must
// never promote it to a terminal failure, cancellation or retry permission.
var ErrHostCaptureUnconfirmed = errors.New("protected host capture requires reattachment")

type hostCaptureProvider interface {
	PrepareHostCapture(context.Context, provider.ExecConfig, string, []string) (string, json.RawMessage, error)
	RestoreHostCapture(runoutput.HostInput, string) (runoutput.HostExecutor, io.Closer, error)
}

// startHostExec starts the run through the protected helper. Until the helper
// runs, a failure proves that nothing was started; afterwards the helper owns
// the process, and only what it reports counts.
func (o *Orchestrator) startHostExec(ctx context.Context, req AgentRunRequest, run RunState, cfg provider.ExecConfig, secrets []string) (*provider.ExecResult, error) {
	if err := o.launchHostHelper(ctx, req, &run, cfg, secrets); err != nil {
		if errors.Is(err, ErrHostCaptureUnconfirmed) {
			return nil, err
		}
		return nil, errors.Join(provider.ErrExecNotStarted, err)
	}
	return o.followHostHelper(ctx, req, run)
}

func (o *Orchestrator) launchHostHelper(ctx context.Context, req AgentRunRequest, run *RunState, cfg provider.ExecConfig, secrets []string) error {
	capability, ok := o.container.(hostCaptureProvider)
	if !ok {
		return errors.New("container provider does not support protected host capture")
	}
	if run.Output == nil || run.Output.Version != 2 || !ValidRunID(run.ID) {
		return errors.New("invalid protected host run")
	}
	directory := filepath.Dir(run.Output.Directory)
	if err := os.MkdirAll(req.HostOutputDir, 0700); err != nil {
		return err
	}
	endpoint, authority, err := capability.PrepareHostCapture(ctx, cfg, directory, []string{"/usr/local/bin/crewship-sidecar", "run-stop-process"})
	if err != nil {
		return err
	}
	o.mu.RLock()
	capacityBytes, capacityRuns := o.hostOutputCapacityBytes, o.hostOutputCapacityRuns
	o.mu.RUnlock()
	input := runoutput.HostInput{CapacityBytes: capacityBytes, CapacityRuns: capacityRuns, Directory: directory, Deadline: run.Output.Deadline, MaxBytes: runoutput.DefaultLimit, Endpoint: endpoint, Authority: authority, Secrets: secrets,
		Command: runoutput.HostCommand{ContainerID: cfg.ContainerID, User: cfg.User, Args: cfg.Cmd, Env: cfg.Env, WorkingDir: cfg.WorkingDir}}
	if cfg.Stdin != nil {
		input.Command.Stdin, err = io.ReadAll(io.LimitReader(cfg.Stdin, (8<<20)+1))
		if err != nil || len(input.Command.Stdin) > 8<<20 {
			return errors.New("host capture stdin exceeds limit")
		}
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return errors.New("protected host capture requires atomic state")
	}
	if err = atomic.Update(ctx, "agent_runs", run.ID, func(raw []byte) ([]byte, error) {
		var current RunState
		if len(raw) == 0 || json.Unmarshal(raw, &current) != nil || current.Status != "running" || !SameRecoveredIdentity(current, *run) {
			return nil, errors.New("host capture run identity changed before creation")
		}
		current.Output.Authority = authority
		current.Output.Endpoint = endpoint
		return json.Marshal(current)
	}); err != nil {
		return err
	}
	run.Output.Authority = authority
	run.Output.Endpoint = endpoint
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The handoff to the helper is as short as it is final: cut off in between,
	// it would leave a helper of which nobody knows what it got.
	handoffCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	pid, err := runoutput.StartHost(handoffCtx, input, []string{executable, "--internal-run-capture"}, []string{})
	if err != nil {
		if pid != 0 {
			return fmt.Errorf("%w: private helper handoff failed", ErrHostCaptureUnconfirmed)
		}
		return err
	}
	return nil
}

// followHostHelper waits until the helper names the process it started. A caller
// that gives up meanwhile does not end that wait: without the name the process
// could be neither watched nor stopped.
func (o *Orchestrator) followHostHelper(ctx context.Context, req AgentRunRequest, run RunState) (*provider.ExecResult, error) {
	directory := filepath.Dir(run.Output.Directory)
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return nil, fmt.Errorf("%w: provider identity persistence failed", ErrHostCaptureUnconfirmed)
	}
	var identity runoutput.HostIdentity
	var err error
	for {
		identity, err = runoutput.ReadHostIdentity(directory)
		if err == nil {
			break
		}
		select {
		case <-startCtx.Done():
			return nil, fmt.Errorf("%w: provider identity unavailable", ErrHostCaptureUnconfirmed)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if identity.ContainerID != req.ContainerID {
		return nil, fmt.Errorf("%w: provider identity mismatched", ErrHostCaptureUnconfirmed)
	}
	if err = atomic.Update(startCtx, "agent_runs", run.ID, func(raw []byte) ([]byte, error) {
		var current RunState
		if len(raw) == 0 || json.Unmarshal(raw, &current) != nil || current.Status != "running" || current.Output == nil || current.Output.Version != 2 || current.ContainerID != req.ContainerID || !SameRecoveredIdentity(current, run) {
			return nil, errors.New("host capture run changed after creation")
		}
		current.ExecID = identity.ExecID
		return json.Marshal(current)
	}); err != nil {
		return nil, fmt.Errorf("%w: provider identity persistence failed", ErrHostCaptureUnconfirmed)
	}
	reader, writer := io.Pipe()
	go func() {
		decoder, decodeErr := runoutput.NewLineDecoder(16*1024*1024, func(line runoutput.Line) error {
			if line.TornJSON() {
				return nil
			}
			// stderr remains available through retained raw output. It must
			// never impersonate a structured CLI result in the live parser.
			if line.Stream != "stdout" {
				line.Data = codexStderrMarker(req.CLIAdapter, line.Data)
				if line.Data == nil {
					return nil
				}
			}
			_, err := writer.Write(append(line.Data, '\n'))
			return err
		})
		if decodeErr == nil {
			decodeErr = runoutput.Follow(ctx, run.Output.Directory, 0, decoder.Push)
		}
		_ = writer.CloseWithError(decodeErr)
	}()
	return &provider.ExecResult{ExecID: identity.ExecID, Reader: reader}, nil
}

func hostRunDirectory(run RunState) (string, error) {
	if run.Output == nil || run.Output.Version != 2 || !ValidRunID(run.ID) || !filepath.IsAbs(run.Output.Directory) || filepath.Clean(run.Output.Directory) != run.Output.Directory || filepath.Base(run.Output.Directory) != "output" || filepath.Base(filepath.Dir(run.Output.Directory)) != run.ID {
		return "", errors.New("invalid protected host location")
	}
	return filepath.Dir(run.Output.Directory), nil
}

func hostRestoreInput(directory string, run RunState) runoutput.HostInput {
	return runoutput.HostInput{Directory: directory, Endpoint: run.Output.Endpoint, Authority: run.Output.Authority, Command: runoutput.HostCommand{ContainerID: run.ContainerID, User: "1001:1001"}}
}

func hostIdentityMatches(identity runoutput.HostIdentity, run RunState) bool {
	return identity.ContainerID == run.ContainerID && identity.Deadline.Equal(run.Output.Deadline) && (run.ExecID == "" || identity.ExecID == run.ExecID)
}

func (o *Orchestrator) hostRunObserver(run RunState) (runoutput.HostExecutor, io.Closer, error) {
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return nil, nil, err
	}
	identity, err := runoutput.ReadHostIdentity(directory)
	if err != nil {
		return nil, nil, err
	}
	if !hostIdentityMatches(identity, run) {
		return nil, nil, errors.New("protected host provider identity changed")
	}
	capability, ok := o.container.(hostCaptureProvider)
	if !ok {
		return nil, nil, errors.New("provider cannot inspect protected host execution")
	}
	return capability.RestoreHostCapture(hostRestoreInput(directory, run), identity.ExecID)
}

// hostRunAt resolves the durable launch mode before legacy tmux probing. A
// failed state read is uncertainty, not permission to claim legacy absence.
func (o *Orchestrator) hostRunAt(ctx context.Context, location RunLocation) (RunState, bool, error) {
	if o.state == nil {
		return RunState{}, false, nil
	}
	raw, err := o.state.Get(ctx, "agent_runs", location.RunID)
	if err != nil {
		return RunState{}, false, err
	}
	if len(raw) == 0 {
		return RunState{}, false, nil
	}
	var run RunState
	if err = json.Unmarshal(raw, &run); err != nil {
		return run, false, err
	}
	if run.Output == nil || run.Output.Version != 2 {
		return run, false, nil
	}
	if run.ID != location.RunID || run.ContainerID != location.ContainerID || run.AgentSlug != location.AgentSlug {
		return run, true, errors.New("protected host runtime location mismatched")
	}
	return run, true, nil
}

func (o *Orchestrator) probeHostRun(ctx context.Context, run RunState, stop bool) (bool, error) {
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return false, err
	}
	if snapshot, err := runoutput.Inspect(ctx, filepath.Join(directory, "output")); err == nil && snapshot.Complete {
		if snapshot.Result.Reason == "exited" {
			return stop, nil
		}
		if o.forcedHostEndConfirmed(ctx, run, snapshot) {
			return stop, nil
		}
		if stop {
			return false, errors.New("forced leader termination does not prove descendant absence")
		}
		return true, nil
	}
	observer, closer, err := o.hostRunObserver(run)
	if err != nil {
		return false, err
	}
	defer closer.Close()
	identity, err := runoutput.ReadHostIdentity(directory)
	if err != nil {
		return false, err
	}
	if stop {
		if err = observer.Stop(ctx, identity.ExecID); err != nil {
			return false, err
		}
	}
	running, _, err := observer.Inspect(ctx, identity.ExecID)
	if err != nil {
		return false, err
	}
	if stop {
		if !running {
			return false, errors.New("leader exit does not prove descendant absence")
		}
		return false, nil
	}
	// Process exit before terminal capture does not imply the output/result is
	// recovered; keep occupancy until protected terminal evidence is durable.
	return true, nil
}

// ProtectedAgentWorks reports whether the process of a protected run is there.
// RunIsAliveAt answers yes for longer, until the run's result is safe, and so
// cannot tell a person that the agent works. Never release anything on a no.
func (o *Orchestrator) ProtectedAgentWorks(ctx context.Context, run RunState) (bool, error) {
	if run.Output == nil || run.Output.Version != 2 {
		return false, errors.New("not a protected run")
	}
	observer, closer, err := o.hostRunObserver(run)
	if err != nil {
		return false, err
	}
	defer closer.Close()
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return false, err
	}
	identity, err := runoutput.ReadHostIdentity(directory)
	if err != nil {
		return false, err
	}
	running, _, err := observer.Inspect(ctx, identity.ExecID)
	return running && err == nil, err
}

// SetHostOutputRoot selects protected transport only through server-owned
// configuration. Request fields cannot change this root or escape its run ID.
func (o *Orchestrator) SetHostOutputRoot(root string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hostOutputRoot = root
}

// SetHostOutputCapacity selects an aggregate protected spool budget. Zero
// values use runoutput defaults; invalid limits fail admission before launch.
func (o *Orchestrator) SetHostOutputCapacity(bytes int64, runs int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hostOutputCapacityBytes, o.hostOutputCapacityRuns = bytes, runs
}

func (o *Orchestrator) configureHostOutput(req *AgentRunRequest) error {
	// Private document runs use the existing direct transport. Selecting the
	// global retained-output default would both violate that policy and make
	// the subsequent private-exec guard refuse every run on configured hosts.
	// Explicit unsupported capture requests remain intact for that guard.
	if req.strictContentPrivacy {
		return nil
	}
	o.mu.RLock()
	root := o.hostOutputRoot
	o.mu.RUnlock()
	if root == "" {
		return nil
	}
	capable, ok := o.container.(interface{ SupportsHostCapture() bool })
	if runtime.GOOS != "linux" || !ok || !capable.SupportsHostCapture() {
		return nil
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return errors.New("invalid configured protected host output root")
	}
	req.HostOutputDir = root
	return nil
}

// Qualify only after execution admission: even the bounded trusted helper
// probe consumes a container exec. Unsupported existing runtimes retain the
// legacy transport; operational inspection errors refuse this launch.
func (o *Orchestrator) qualifyHostOutput(ctx context.Context, req *AgentRunRequest) error {
	if req.HostOutputDir == "" {
		return nil
	}
	qualifier, ok := o.container.(interface {
		QualifyHostCapture(context.Context, string) (bool, error)
	})
	if !ok {
		req.HostOutputDir = ""
		return nil
	}
	qualified, err := qualifier.QualifyHostCapture(ctx, req.ContainerID)
	if err != nil {
		return fmt.Errorf("qualify protected host capture: %w", err)
	}
	if !qualified {
		req.HostOutputDir = ""
	}
	return nil
}

func (o *Orchestrator) hostRunDirectoryInRoot(run RunState) (string, error) {
	directory, err := hostRunDirectory(run)
	if err != nil {
		return "", err
	}
	o.mu.RLock()
	root := o.hostOutputRoot
	o.mu.RUnlock()
	if root == "" || directory != filepath.Join(root, run.ID) {
		return "", errors.New("retained host output is outside configured root")
	}
	return directory, nil
}

func (o *Orchestrator) validatedHostRunDirectory(run RunState) (string, error) {
	directory, err := o.hostRunDirectoryInRoot(run)
	if err != nil {
		return "", err
	}
	identity, err := runoutput.ReadHostIdentity(directory)
	if err != nil {
		return "", err
	}
	if !hostIdentityMatches(identity, run) {
		return "", errors.New("retained host provider identity mismatched")
	}
	return directory, nil
}

func (o *Orchestrator) ReplayRetainedRun(ctx context.Context, run RunState, project func(runoutput.Line) error, complete func(runoutput.Snapshot) error) (runoutput.Snapshot, error) {
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return runoutput.Snapshot{}, err
	}
	return runoutput.ReplayHost(ctx, directory, 16*1024*1024, project, complete)
}

// ReplayRetainedRunBatches is ReplayRetainedRun with up to batch lines at once.
func (o *Orchestrator) ReplayRetainedRunBatches(ctx context.Context, run RunState, batch int, project func([]runoutput.Line) error, complete func(runoutput.Snapshot) error) (runoutput.Snapshot, error) {
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return runoutput.Snapshot{}, err
	}
	return runoutput.ReplayHostBatches(ctx, directory, 16*1024*1024, batch, project, complete)
}

// AcknowledgeRetainedRunResult is called only after downstream history and the
// work ledger have committed. It never races a locally owned RunAgent or uses
// leader-only forced exit as permission to release runtime occupancy.
func (o *Orchestrator) AcknowledgeRetainedRunResult(ctx context.Context, run RunState, snapshot runoutput.Snapshot, authoritativeStatus ...string) error {
	if err := snapshot.Validate(); err != nil {
		return err
	}
	if !snapshot.Complete {
		return errors.New("cannot acknowledge incomplete retained output")
	}
	actual, err := o.ReadRetainedRunResult(ctx, run)
	if err != nil {
		return err
	}
	if !actual.Complete || actual.Sequence != snapshot.Sequence || actual.Result == nil || *actual.Result != *snapshot.Result {
		return errors.New("retained terminal acknowledgement mismatched source")
	}
	if snapshot.Result.Reason != "exited" && !o.forcedHostEndConfirmed(ctx, run, snapshot) {
		// The work may have been settled by this proof.
		if ended, _, err := o.RunEndedLeavingNothing(ctx, run); err != nil || !ended {
			return fmt.Errorf("%w: forced process end lacks whole-runtime absence or a stop receipt", ErrHostCaptureUnconfirmed)
		}
	}
	status := ""
	if len(authoritativeStatus) > 1 {
		return errors.New("ambiguous retained authoritative status")
	}
	if len(authoritativeStatus) == 1 {
		switch authoritativeStatus[0] {
		case "COMPLETED":
			status = "completed"
		case "FAILED", "TIMEOUT":
			status = "error"
		case "CANCELLED":
			status = "cancelled"
		default:
			return errors.New("invalid retained authoritative status")
		}
	}
	analysis, analysisErr := o.AnalyzeRetainedRun(ctx, run)
	if status == "" || status == "completed" {
		if analysisErr != nil {
			return analysisErr
		}
		if analysis.Unknown {
			return fmt.Errorf("%w: CLI terminal semantics unknown", ErrHostCaptureUnconfirmed)
		}
		if status == "completed" && analysis.Failed {
			return errors.New("authoritative success contradicts retained failure")
		}
	}

	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	if _, owned := o.agentRuns.Load(run.ID); owned {
		return fmt.Errorf("%w: local invocation still owns outcome", ErrHostCaptureUnconfirmed)
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return errors.New("retained outcome acknowledgement requires atomic state")
	}
	return atomic.Update(ctx, "agent_runs", run.ID, func(raw []byte) ([]byte, error) {
		if len(raw) == 0 {
			return nil, errors.New("retained run disappeared before acknowledgement")
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if !SameRecoveredIdentity(current, run) {
			return nil, errors.New("retained run changed before acknowledgement")
		}
		if current.Status != "running" && status == "" {
			return raw, nil
		}
		current.Output.RetainedResult = &snapshot
		current.Status = status
		if current.Status == "" {
			current.Status = "error"
			if snapshot.Result.Reason == "exited" && snapshot.Result.ExitCode == 0 && !analysis.Failed {
				current.Status = "completed"
			}
		}
		current.LastActivity = time.Now()
		return json.Marshal(current)
	})
}

func (o *Orchestrator) CollectRetainedRun(ctx context.Context, run RunState, cutoff time.Time) (bool, error) {
	directory, err := hostRunDirectory(run)
	if err != nil {
		return false, err
	}
	o.mu.RLock()
	root := o.hostOutputRoot
	o.mu.RUnlock()
	if root == "" || directory != filepath.Join(root, run.ID) {
		return false, errors.New("retained collection outside configured root")
	}
	if run.Output.Collected {
		return false, nil
	}
	collected, err := runoutput.CollectHost(ctx, directory, cutoff)
	if err != nil {
		return false, err
	}
	if !collected {
		if _, sourceErr := os.Lstat(filepath.Join(directory, "output")); sourceErr == nil {
			return false, nil
		} else if !errors.Is(sourceErr, os.ErrNotExist) {
			return false, sourceErr
		}
		complete, receiptErr := runoutput.HostCollectionComplete(ctx, directory)
		if receiptErr != nil {
			return false, receiptErr
		}
		if !complete {
			return false, nil
		}
	}

	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return false, errors.New("retained collection acknowledgement requires atomic state")
	}
	err = atomic.Update(ctx, "agent_runs", run.ID, func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if !SameRecoveredIdentity(current, run) {
			return nil, errors.New("retained collection identity changed")
		}
		current.Output.Collected = true
		return json.Marshal(current)
	})
	return err == nil, err
}

// RetainedEndConfirmed reports whether a complete retained capture proves the
// execution left nothing running: the main process exited on its own, or a
// forced end (cancel, output limit, output error) is backed by whole-runtime
// absence or a whole-tree stop receipt. Settling work from a capture requires
// it, exactly like every other retained settlement path.
func (o *Orchestrator) RetainedEndConfirmed(ctx context.Context, run RunState, snapshot runoutput.Snapshot) bool {
	if snapshot.Result == nil {
		return false
	}
	return snapshot.Result.Reason == "exited" || o.forcedHostEndConfirmed(ctx, run, snapshot)
}

// forcedHostEndConfirmed reports whether a retained run that did not exit on
// its own provably left nothing it still parents running. Whole-runtime
// absence always counts, and so does the end of the start it ran in.
// A run CaptureHost ended through the provider's stop (cancellation, deadline,
// output cap or capture error) also counts when that stop recorded that the
// leader's whole process tree (its session and every descendant) was killed
// and the execution itself was terminal (runoutput.RecordHostStopConfirmed).
// That receipt is bound to the execution identity recorded at launch, so a
// shared, long-lived container no longer has to disappear before such a run
// can settle (#4774, #4824). The reason only says why the stop happened; the
// receipt is what proves its effect.
func (o *Orchestrator) forcedHostEndConfirmed(ctx context.Context, run RunState, snapshot runoutput.Snapshot) bool {
	if ended, err := RunRuntimeEnded(ctx, o.container, run); err == nil && ended {
		return true
	}
	if snapshot.Result == nil || !providerStoppedReason(snapshot.Result.Reason) {
		return false
	}
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return false
	}
	identity, err := runoutput.ReadHostIdentity(directory)
	if err != nil || identity.ContainerID != run.ContainerID || identity.ExecID == "" || (run.ExecID != "" && identity.ExecID != run.ExecID) ||
		run.Output == nil || !identity.Deadline.Equal(run.Output.Deadline) {
		return false
	}
	confirmed, err := runoutput.HostStopConfirmed(directory, identity.ExecID)
	return err == nil && confirmed
}

// providerStoppedReason reports whether CaptureHost records reason only after it
// asked the provider to stop the execution (runoutput.CaptureHost: the output
// cap and a capture error cancel the run context, which stops the execution
// exactly like a deadline or cancellation does).
func providerStoppedReason(reason string) bool {
	switch reason {
	case "execution_cancelled", "output_limit", "output_error":
		return true
	}
	return false
}
