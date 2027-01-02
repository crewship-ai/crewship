package terminal

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/provider"
)

// hereContainer runs commands on this host, as a container would its own.
type hereContainer struct {
	*covContainer
	refuseSignals bool
}

func (c hereContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if c.refuseSignals {
		cfg.Cmd = slices.Clone(cfg.Cmd)
		cfg.Cmd[2] = "kill() { return 1; }\n" + cfg.Cmd[2]
	}
	cmd := exec.CommandContext(ctx, cfg.Cmd[0], cfg.Cmd[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, _ := cmd.CombinedOutput()
	return &provider.ExecResult{ExecID: "here", Reader: io.NopCloser(bytes.NewReader(out))}, nil
}

// openWindow starts a shell as a terminal does and types lines into it. Each
// line writes the pid of what it has started into a file of its own.
func openWindow(t *testing.T, marker string, lines ...string) (shell int, started []int) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("/bin/bash", "-i", "-s", marker)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL) })
	for i, line := range lines {
		file := filepath.Join(dir, strconv.Itoa(i))
		_, err := fmt.Fprintf(in, line+"\n", file)
		require.NoError(t, err)
		var pid int
		require.Eventually(t, func() bool {
			raw, _ := os.ReadFile(file)
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			return pid > 0 && strings.HasSuffix(string(raw), "\n")
		}, 10*time.Second, 20*time.Millisecond, line)
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		started = append(started, pid)
	}
	return cmd.Process.Pid, started
}

func atWork(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, rest, ok := strings.Cut(string(raw), ") ")
	return ok && !strings.HasPrefix(rest, "Z")
}

func TestEndShell_EndsOneWindowAndNothingElse(t *testing.T) {
	h := &Handler{container: hereContainer{covContainer: &covContainer{}}, logger: silentLogger()}
	marker, other := newShellMarker(), newShellMarker()
	shell, started := openWindow(t, marker,
		`sleep 300 & echo $! > %s`,
		`nohup sleep 300 >/dev/null 2>&1 & echo $! > %s`,
		`sh -c 'trap "" HUP TERM; echo $$ > %s; while :; do sleep 1; done' &`,
		// A tmux server started here is just like this one: it has the
		// environment of the window, and a session of its own.
		`setsid sh -c 'echo $$ > %s; exec sleep 300' &`)
	otherShell, otherStarted := openWindow(t, other, `sleep 300 & echo $! > %s`)

	require.NoError(t, h.runEndShell(t.Context(), "c", marker))
	require.False(t, atWork(shell), "the shell")
	for i, what := range []string{"a background command", "a command under nohup", "a command that ignores the hangup"} {
		require.False(t, atWork(started[i]), what)
	}
	require.True(t, atWork(started[3]), "a session of its own, as of the agents, goes on")
	require.True(t, atWork(otherShell), "the other window")
	require.True(t, atWork(otherStarted[0]), "a command of the other window")

	require.ErrorIs(t, h.runEndShell(t.Context(), "c", marker), errShellNotFound)
	require.True(t, atWork(otherShell))
}

// A security profile may refuse a signal from within the container.
func TestEndShell_TellsOfARefusedSignal(t *testing.T) {
	t.Parallel()
	h := &Handler{container: hereContainer{covContainer: &covContainer{}, refuseSignals: true}, logger: silentLogger()}
	marker := newShellMarker()
	shell, _ := openWindow(t, marker)
	require.ErrorContains(t, h.runEndShell(t.Context(), "c", marker), "left "+strconv.Itoa(shell))
	require.True(t, atWork(shell))
}

// "exec zsh" puts another program in the place of the shell, without its marker.
func TestEndShell_TellsOfAReplacedShell(t *testing.T) {
	t.Parallel()
	h := &Handler{container: hereContainer{covContainer: &covContainer{}}, logger: silentLogger()}
	marker := newShellMarker()
	shell, started := openWindow(t, marker, `exec sh -c 'echo $$ > %s; exec sleep 300'`)
	require.Equal(t, shell, started[0])
	require.ErrorIs(t, h.runEndShell(t.Context(), "c", marker), errShellNotFound)
	require.True(t, atWork(shell))
}
