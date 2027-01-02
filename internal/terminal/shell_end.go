package terminal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// endShellTimeout covers the grace endShellScript gives and a slow runtime.
const endShellTimeout = 15 * time.Second

// endShellScript ends one window: the process named by the marker $1 and all
// that share its session. Closing the connection ends none of them, in Docker or
// Podman, and a shell that stays keeps its crew from ever counting as idle.
//
// The marker is an argument and not in the environment, because a tmux server
// first started from this shell inherits the environment and may hold agents by
// now. That server, like anything started with setsid, has a session of its own
// and is left alone. So are other windows.
//
// A shell that has only just been started may not be there yet, hence the wait.
const endShellScript = `m=$1 l= r= n=0
stat() { { read -r s < "/proc/$p/stat"; } 2>/dev/null || return 1; set -- ${s##*) }; st=$1 sid=$4; }
find() { for d in /proc/[0-9]*; do p=${d#/proc/}
 [ "$p" != "$$" ] && stat && [ "$sid" = "$p" ] && { tr '\0' '\n' < "$d/cmdline"; } 2>/dev/null | grep -qxF -e "$m" && l=$p && return 0
done; return 1; }
left() { r=; for d in /proc/[0-9]*; do p=${d#/proc/}; stat && [ "$sid" = "$l" ] && [ "$st" != Z ] && r="$r $p"; done; [ -n "$r" ]; }
nap() { sleep 0.2 2>/dev/null || sleep 1; }
until find; do n=$((n+1)); [ $n -lt 10 ] || { echo absent; exit 0; }; nap; done
if left; then kill -HUP $r 2>/dev/null; kill -CONT $r 2>/dev/null; fi
n=0; while [ $n -lt 10 ] && left; do nap; n=$((n+1)); done
n=0; while [ $n -lt 10 ] && left; do kill -KILL $r 2>/dev/null; nap; n=$((n+1)); done
if left; then echo "left$r"; exit 1; fi
echo ended`

// errShellNotFound says that no process carries the marker. The shell has ended,
// or the person replaced it, as "exec zsh" does, and nothing names it any more.
var errShellNotFound = errors.New("no process carries the marker of the window")

// newShellMarker names one window among the processes of its container.
func newShellMarker() string { return "crewship-terminal-" + rand.Text() }

// endShell ends what a closed window leaves in the container. The request is
// over by then, so its context is not used for more than its values.
func (h *Handler) endShell(ctx context.Context, containerID, execID, marker string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endShellTimeout)
	defer cancel()
	// Somebody who typed exit has ended the shell, and what they left running
	// then they left on purpose.
	running, _, inspectErr := h.container.ExecInspect(ctx, execID)
	if inspectErr == nil && !running {
		return
	}
	err := h.runEndShell(ctx, containerID, marker)
	if errors.Is(err, errShellNotFound) && inspectErr != nil {
		return // nobody says that there is a shell
	}
	if err != nil {
		h.logger.Warn("terminal: a closed window may have left its shell in the container", "container", containerID, "error", err)
	}
}

// runEndShell fails when something is left. That is so on a host whose security
// profile refuses a signal from within the container, as AppArmor does under
// Podman run by root.
func (h *Handler) runEndShell(ctx context.Context, containerID, marker string) error {
	res, err := h.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", endShellScript, "sh", marker},
		User:        "1001:1001",
	})
	if err != nil {
		return err
	}
	if res == nil || res.Reader == nil {
		return fmt.Errorf("no answer from the runtime")
	}
	defer res.Reader.Close()
	defer context.AfterFunc(ctx, func() { _ = res.Reader.Close() })()
	out, err := io.ReadAll(io.LimitReader(res.Reader, 64*1024))
	if err != nil {
		return err
	}
	switch answer := strings.TrimSpace(string(out)); answer {
	case "ended":
		return nil
	case "absent":
		return errShellNotFound
	default:
		return fmt.Errorf("unexpected answer %q", answer)
	}
}
