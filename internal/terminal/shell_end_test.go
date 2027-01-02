package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
)

// shellBox is a container whose processes are its own and the shell of one
// window. As in Docker and Podman, a closed connection does not end the shell.
type shellBox struct {
	*covInteractive
	open  atomic.Bool
	ended atomic.Value
}

func (b *shellBox) ExecInteractive(ctx context.Context, cfg provider.InteractiveExecConfig) (*provider.InteractiveExecResult, error) {
	b.open.Store(true)
	return b.covInteractive.ExecInteractive(ctx, cfg)
}

func (b *shellBox) ExecInspect(_ context.Context, execID string) (bool, int, error) {
	return execID == "iexec-cov" && b.open.Load(), 0, nil
}

func (b *shellBox) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	answer := ""
	switch joined := strings.Join(cfg.Cmd, " "); {
	case strings.Contains(joined, "crewship-idle-census-end"):
		answer = "50\n0 1 0 docker-init\n1001 7 1 sleep\n1001 50 0 sh\n"
		if b.open.Load() {
			answer += "1001 60 0 bash\n"
		}
		answer += "crewship-idle-census-end\n"
	case slices.Contains(cfg.Cmd, endShellScript):
		b.ended.Store(cfg.Cmd[len(cfg.Cmd)-1])
		b.open.Store(false)
		answer = "ended\n"
	default:
		return b.covInteractive.Exec(ctx, cfg)
	}
	return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(answer))}, nil
}

// A crew whose terminal had been opened once never counted as idle again, and a
// change of its allowed domains or image waited for good.
func TestClosedTerminal_LeavesItsCrewIdle(t *testing.T) {
	v := newTestValidator(t)
	serverSide, _ := net.Pipe()
	box := &shellBox{covInteractive: &covInteractive{covContainer: &covContainer{states: []string{"running"}}, conn: serverSide}}
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	orch := orchestrator.New(box, state, silentLogger())
	h := New(box, v, seedTerminalDB(t), silentLogger(), nil)
	h.SetContainerHolder(func(crewID string) func() { return orch.RetainCrewContainer(crewID, "") })
	idle := func() error { return orch.VerifyRuntimeIdle(t.Context(), "c1", "crewship-team-crew-a") }
	require.NoError(t, idle())

	conn, done := dialTerminalDone(t, h)
	authAndInit(t, conn, v, map[string]any{"crew_id": "c1", "crew_slug": "crew-a"})
	require.Eventually(t, func() bool { return box.config() != nil }, 3*time.Second, 5*time.Millisecond)
	require.ErrorIs(t, idle(), provider.ErrRuntimeOccupied, "somebody works in the window")

	require.NoError(t, conn.Close())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	require.NoError(t, idle())
	cmd := box.config().Cmd
	require.Equal(t, cmd[len(cmd)-1], box.ended.Load(), "only this window is ended")
}

func TestClosedTerminal_ShellThatExitedIsNotLookedFor(t *testing.T) {
	c := &covContainer{inspectRunning: false}
	h := &Handler{container: c, logger: silentLogger()}
	h.endShell(t.Context(), "c", "iexec-cov", "m")
	require.Empty(t, c.execCalls)
}

// answerBox answers the end of a shell in one way.
type answerBox struct {
	*covContainer
	answer string
}

func (b answerBox) Exec(context.Context, provider.ExecConfig) (*provider.ExecResult, error) {
	return &provider.ExecResult{ExecID: "end", Reader: io.NopCloser(strings.NewReader(b.answer))}, nil
}

func TestClosedTerminal_WarnsOfAShellThatMayStay(t *testing.T) {
	for name, c := range map[string]struct {
		answer     string
		inspectErr error
		warns      bool
	}{
		"ended":                                  {answer: "ended\n"},
		"refused signal":                         {answer: "left 60\n", warns: true},
		"replaced shell that still runs":         {answer: "absent\n", warns: true},
		"no shell, and the runtime cannot tell":  {answer: "absent\n", inspectErr: errors.New("gone")},
		"refused, and the runtime cannot tell":   {answer: "left 60\n", inspectErr: errors.New("gone"), warns: true},
		"the runtime ended before it could look": {answer: "", warns: true},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			h := &Handler{container: answerBox{&covContainer{inspectRunning: true, inspectErr: c.inspectErr}, c.answer}, logger: slog.New(slog.NewTextHandler(&log, nil))}
			h.endShell(t.Context(), "c", "iexec-cov", "m")
			require.Equal(t, c.warns, strings.Contains(log.String(), "may have left its shell"), log.String())
		})
	}
}
