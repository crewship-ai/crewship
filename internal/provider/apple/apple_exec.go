package apple

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
)

// execRunningExitCode is the exit code ExecInspect reports for an exec that has
// not finished yet. It is deliberately not 0: several callers throw the running
// flag away and branch on the code alone (routes_files.go, keeper_execute.go,
// exec_sidecar.go's prep paths), so a 0 for "no result yet" reads as success.
// -1 is the same "no usable status" value the finished path uses when the exit
// status cannot be determined, so those callers fail closed either way.
const execRunningExitCode = -1

// execWaitDelay bounds how long cmd.Wait spends waiting for an exec's output
// pipes to close after the `container` process itself has exited.
//
// Stdout and Stderr on both exec paths are an execSpool — an io.Writer, not an
// *os.File — so os/exec gives the child a real pipe and copies out of it in a
// goroutine. Wait blocks on that goroutine until every write end of the pipe
// is closed, and a descendant the CLI leaves behind holds one. A single orphan
// therefore hung Wait for its whole lifetime, and nothing downstream recovered:
// registerExec closes entry.done only after Wait returns, so ExecInspect
// reported the exec as running indefinitely and collectFinishedExecs never
// reclaimed the entry (#2037).
//
// WaitDelay is the answer at THIS site and not at the sibling one.
// AppleContainerBuilder.Build reads through StdoutPipe, where both ends are
// *os.File: no copying goroutine exists, so WaitDelay has nothing to interrupt
// and process-group signalling was the only lever (#2030, #2032). Here it is
// the reverse — verified by execution in #2037.
//
// The value is generous because it can only ever elapse when something really
// is holding the pipes. A command whose descendants all exited closes them with
// its last descriptor and Wait returns at once, whatever this is set to; no
// output is lost and no exit status is affected in that case.
const execWaitDelay = 5 * time.Second

// newExecCmd builds one `container` invocation for an exec session, carrying
// the WaitDelay that keeps a stray descendant from pinning cmd.Wait.
//
// The delay is applied here, before Start, rather than next to the Wait in
// registerExec — which would read as the more natural single place for it.
// Start spawns a goroutine to watch the command's context, and that goroutine
// reads WaitDelay when the context is done (os/exec's watchCtx). Setting the
// field after Start is therefore an unsynchronised write to one a live
// goroutine may read, and every caller here passes a cancellable context.
func newExecCmd(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "container", args...)
	cmd.WaitDelay = execWaitDelay
	return cmd
}

func (p *Provider) ContainerStats(_ context.Context, _ string) (*provider.ContainerMetrics, error) {
	return nil, fmt.Errorf("container stats not supported on Apple Containers")
}

// Exec runs a command inside a container via the Apple Container CLI exec.
// It returns a reader for stdout/stderr and tracks the exec process for ExecInspect.
//
// Its only failures come from before the CLI ran, so they all prove that no
// process was started.
func (p *Provider) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	res, err := p.startExec(ctx, cfg)
	if err != nil {
		return nil, errors.Join(provider.ErrExecNotStarted, err)
	}
	return res, nil
}

func (p *Provider) startExec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	user, err := p.resolveExecUser(ctx, "exec", cfg.ContainerID, cfg.User, cfg.AllowPrivileged)
	if err != nil {
		return nil, err
	}
	if cfg.Cmd, cfg.Env, err = p.confineExplicitExecUser(ctx, cfg.ContainerID, cfg.User, user, cfg.Cmd, cfg.Env); err != nil {
		return nil, fmt.Errorf("exec: %w", err)
	}

	args := []string{"exec"}

	// -i is required for the CLI to attach our stdin. Without it `sh` (no
	// operands) reads its commands from a stream already at EOF: it runs
	// nothing and exits 0. That is how the merged preflight batch — which
	// delivers its script over stdin so credentials never reach argv — silently
	// executed nothing on macOS while reporting success, and the run then died
	// on a missing .mcp.json three layers later (#1779). Verified on 1.2.0:
	// without -i a piped `exit 7` script produced no output and exit 0; with
	// -i it printed and exited 7.
	if cfg.Stdin != nil {
		args = append(args, "-i")
	}

	// Values travel off argv (#5497); see execEnv.
	env, err := p.execEnvFor(cfg.Env)
	if err != nil {
		return nil, err
	}
	args = append(args, env.args...)
	if cfg.WorkingDir != "" {
		args = append(args, "--workdir", cfg.WorkingDir)
	}
	args = append(args, "--user", user)

	args = append(args, cfg.ContainerID)
	args = append(args, cfg.Cmd...)

	cmd := newExecCmd(ctx, args)
	start, err := env.attach(cmd)
	if err != nil {
		return nil, err
	}

	// Attach stdin when supplied so oversized agent prompts (too large to pass
	// as an argv element) reach the CLI. nil leaves stdin unset — the historic
	// behaviour.
	if cfg.Stdin != nil {
		cmd.Stdin = cfg.Stdin
	}

	// A spool rather than an io.Pipe: the process must be able to finish (and
	// so produce a real exit code) whether or not the caller drains it. See
	// execSpool's doc comment.
	spool := newExecSpool()
	cmd.Stdout = spool
	cmd.Stderr = spool

	if err := start(); err != nil {
		return nil, fmt.Errorf("exec start: %w", err)
	}

	containerID := cfg.ContainerID
	execID := p.registerExec(cmd, func() {
		spool.closeWrite()
		// Say when output was dropped rather than handing back a silently
		// shortened stream.
		if n := spool.droppedBytes(); n > 0 {
			p.logger.Warn("exec output truncated: reader closed or fell behind",
				"container", provider.ShortID(containerID), "dropped_bytes", n)
		}
	})

	return &provider.ExecResult{
		ExecID: execID,
		Reader: spool,
	}, nil
}

// confineExplicitExecUser confines an exec whose caller named a non-agent
// user (the sidecar UID, root); see dockerutil.ConfineExec. The command runs
// under `/usr/bin/env -i` with a fixed environment. The returned Env
// overrides the loader variables for env(1) itself; it carries no secret and
// travels off argv like any other exec environment (execEnvFor). An empty
// caller user resolved to the container's own configured user, the agent,
// which keeps the container environment.
//
// Before a confined exec the container's configured environment (image plus
// crew containerEnv, from `container inspect`) is checked, as on Docker and
// Podman (security review 5, finding 5): a presence-only loader variable
// would make env(1) exit 0 without running the command, and other loader variables are
// refused too: nobody has verified that the CLI's exec replaces a container
// variable instead of appending a duplicate. On a CLI whose
// environment transport is not verified the override Env is left out rather
// than failing every root step, so there any loader variable in the
// container environment is refused too: env(1) would run as root with it.
func (p *Provider) confineExplicitExecUser(ctx context.Context, containerID, callerUser, resolvedUser string, cmd, env []string) ([]string, []string, error) {
	if callerUser == "" {
		return cmd, env, nil
	}
	confinedCmd, confinedEnv, err := dockerutil.ConfineExec(resolvedUser, cmd, env)
	if err != nil || dockerutil.IsAgentExecUser(resolvedUser) {
		return confinedCmd, confinedEnv, err
	}
	info, err := p.inspectContainer(ctx, containerID)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect container %s before a privileged exec: %w", containerID, err)
	}
	containerEnv := info.Configuration.InitProcess.Environment
	if checkExecEnvCLIVersion(p.cliVersion) != nil {
		if err := dockerutil.CheckUnoverriddenExecContainerEnv(containerEnv); err != nil {
			return nil, nil, err
		}
		return confinedCmd, nil, nil
	}
	// Even a verified CLI may append the exec Env to the container's
	// environment rather than replace the same-named variables, so the empty
	// LD_AUDIT, LD_PRELOAD, … in confinedEnv are not relied on: a container
	// that sets one is refused (security review 7, finding 1).
	if err := dockerutil.CheckAppendedExecContainerEnv(containerEnv); err != nil {
		return nil, nil, err
	}
	return confinedCmd, confinedEnv, nil
}

// resolveExecUser returns the user an exec must run as, or an error refusing to
// run at all — the #1158 fail-closed guard, mirroring the Docker provider.
//
// Two separate things are enforced. An EMPTY user is resolved to the
// container's real configured run-as user (ContainerUser, the same source
// keeper's /execute path uses) instead of being left to the CLI, which would
// otherwise fall back to the image's default — root on nearly every base image;
// `container exec --user root` demonstrably worked here. And a PRIVILEGED user
// is refused however it arrives, so an explicit "0"/"root"/"0:0" from a call
// site is caught too.
//
// allowPrivileged is the single audited exception, set only by the
// orchestrator's root-requiring preflight steps (sidecar kill, dual-writer file
// pre-create). It never covers the resolve branch: if the container has no safe
// user of its own we refuse regardless, because "root by omission" is exactly
// the accident the guard exists to prevent.
func (p *Provider) resolveExecUser(ctx context.Context, op, containerID, user string, allowPrivileged bool) (string, error) {
	if user == "" {
		resolved, err := p.ContainerUser(ctx, containerID)
		if err != nil {
			return "", fmt.Errorf("%s: resolve run-as user for container %s: %w", op, containerID, err)
		}
		if resolved == "" || provider.IsPrivilegedExecUser(resolved) {
			return "", fmt.Errorf("%s: container %s has no safe non-root user configured (resolved %q); refusing to exec without an explicit user", op, containerID, resolved)
		}
		user = resolved
	}
	if !allowPrivileged && provider.IsPrivilegedExecUser(user) {
		return "", fmt.Errorf("%s: refusing to run as privileged user %q in container %s", op, user, containerID)
	}
	return user, nil
}

// registerExec allocates an exec ID, registers the started command for
// ExecInspect tracking, and spawns the goroutine that waits for it to finish,
// records the exit code and closes the entry's done channel. cleanup runs as
// the goroutine returns (after done is closed), closing the caller's pipe
// writers so readers observe EOF.
//
// The Wait below is bounded only because the command was built by newExecCmd:
// an orphaned descendant holding the output pipes would otherwise keep this
// goroutine, entry.done and the whole entry alive forever (#2037). It still
// waits on the stdin copier where there is one, so ExecInteractive callers
// must close their end of the terminal pipe as they always have.
func (p *Provider) registerExec(cmd *exec.Cmd, cleanup func()) string {
	execID := fmt.Sprintf("apple-exec-%d", p.execSeq.Add(1))

	entry := &execEntry{
		cmd:  cmd,
		done: make(chan struct{}),
	}

	p.mu.Lock()
	p.execs[execID] = entry
	p.mu.Unlock()

	go func() {
		defer cleanup()
		err := cmd.Wait()
		switch {
		case err == nil:
			entry.exitCode = 0
		case cmd.ProcessState != nil:
			// Read the status off the process, not off Wait's error. Wait can
			// fail for reasons that have nothing to do with how the command
			// ended (an I/O error while copying its streams); stamping -1 in
			// that case threw away an exit code the kernel had already given
			// us, so a command that exited 7 was reported as "unknown".
			entry.exitCode = cmd.ProcessState.ExitCode()
		default:
			entry.exitCode = -1
		}
		// Written before the close so any reader that observes done is
		// guaranteed to see both fields (channel-close happens-before).
		entry.finishedAt = time.Now()
		close(entry.done)
	}()

	return execID
}

// ExecInspect checks if an exec process is still running and returns its exit code.

func (p *Provider) ExecInspect(_ context.Context, execID string) (bool, int, error) {
	p.mu.RLock()
	entry, ok := p.execs[execID]
	p.mu.RUnlock()

	if !ok {
		return false, -1, fmt.Errorf("exec %s not found", execID)
	}

	select {
	case <-entry.done:
		return false, entry.exitCode, nil
	default:
		return true, execRunningExitCode, nil
	}
}

// ExecInteractive creates an interactive TTY exec session with bidirectional I/O.

func (p *Provider) ExecInteractive(ctx context.Context, cfg provider.InteractiveExecConfig) (*provider.InteractiveExecResult, error) {
	// InteractiveExecConfig has no AllowPrivileged field: the web terminal is
	// reachable from a request, so there is no audited root exception here.
	user, err := p.resolveExecUser(ctx, "exec interactive", cfg.ContainerID, cfg.User, false)
	if err != nil {
		return nil, err
	}
	if cfg.Cmd, cfg.Env, err = p.confineExplicitExecUser(ctx, cfg.ContainerID, cfg.User, user, cfg.Cmd, cfg.Env); err != nil {
		return nil, fmt.Errorf("exec interactive: %w", err)
	}

	args := []string{"exec", "--tty"}

	// Values travel off argv (#5497); see execEnv.
	env, err := p.execEnvFor(cfg.Env)
	if err != nil {
		return nil, err
	}
	args = append(args, env.args...)
	if cfg.WorkingDir != "" {
		args = append(args, "--workdir", cfg.WorkingDir)
	}
	args = append(args, "--user", user)

	args = append(args, cfg.ContainerID)
	args = append(args, cfg.Cmd...)

	cmd := newExecCmd(ctx, args)
	start, err := env.attach(cmd)
	if err != nil {
		return nil, err
	}

	// Stdin stays a pipe (the terminal writes into it); stdout is spooled for
	// the same reason as in Exec — a session whose reader goes away must still
	// let the process finish and report a real exit code.
	stdinR, stdinW := io.Pipe()
	stdout := newExecSpool()

	cmd.Stdin = stdinR
	cmd.Stdout = stdout
	cmd.Stderr = stdout

	if err := start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, fmt.Errorf("exec interactive start: %w", err)
	}

	execID := p.registerExec(cmd, func() {
		stdinR.Close()
		stdout.closeWrite()
	})

	conn := &pipeReadWriteCloser{
		Reader: stdout,
		Writer: stdinW,
		closeFn: func() error {
			stdinW.Close()
			stdout.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			return nil
		},
	}

	return &provider.InteractiveExecResult{
		ExecID: execID,
		Conn:   conn,
	}, nil
}

// ExecResize is a no-op for Apple Containers (CLI does not support resize).

func (p *Provider) ExecResize(_ context.Context, _ string, _, _ uint16) error {
	return nil
}

// RemoveCrewVolumes removes persistent home/tools directories for a crew.
// Apple Containers uses host-side directories instead of Docker named volumes.

type pipeReadWriteCloser struct {
	io.Reader
	io.Writer
	closeFn func() error
}

// Close closes both the reader and writer pipes.
func (p *pipeReadWriteCloser) Close() error {
	return p.closeFn()
}

// CopyToContainer is not supported on Apple Containers.

func (p *Provider) gcExecs() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.collectFinishedExecs(time.Now())
		}
	}
}

// execRetention is how long a finished exec entry stays inspectable.
//
// Every caller runs a command and inspects it afterwards, so collecting an
// entry the instant its process exited raced them: the sweep could land in
// that window and turn a completed exec into "exec ... not found" with exit
// code -1 — a fabricated failure for a command that had succeeded. The grace
// period is generous because the entries are tiny (a *exec.Cmd and a closed
// channel) and the failure it prevents is silent.
const execRetention = 10 * time.Minute

// collectFinishedExecs drops entries whose process finished more than
// execRetention ago. now is a parameter so the window is testable without
// sleeping.
func (p *Provider) collectFinishedExecs(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, entry := range p.execs {
		select {
		case <-entry.done:
			// finishedAt is safe to read here: it is written before done is
			// closed, and we only reach this branch once it is.
			if now.Sub(entry.finishedAt) >= execRetention {
				delete(p.execs, id)
			}
		default:
		}
	}
}
