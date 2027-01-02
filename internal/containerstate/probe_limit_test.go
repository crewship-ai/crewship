//go:build unix

package containerstate

import (
	"bytes"
	"context"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// hostShell runs the probes in a local shell that sees only dir on its PATH.
type hostShell struct {
	*stubContainer
	dir string
}

func (h hostShell) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	cmd := osexec.CommandContext(ctx, "/bin/sh", cfg.Cmd[1:]...)
	cmd.Env = []string{"PATH=" + h.dir}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return &provider.ExecResult{Reader: io.NopCloser(bytes.NewReader(out))}, nil
}

func writeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestProbesRunWithAndWithoutTimeoutTool(t *testing.T) {
	for _, tc := range []struct{ name, timeout, want string }{
		{"no timeout tool", "", "direct"},
		{"unusable timeout tool", "exit 1", "direct"},
		{"timeout tool", `shift 3; BOUNDED=yes exec "$@"`, "bounded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			version := `[ "$BOUNDED" = yes ] && v=bounded || v=direct`
			writeTool(t, dir, "true", "exit 0")
			writeTool(t, dir, "dpkg-query", version+`; printf 'git\t%s\n' "$v"`)
			writeTool(t, dir, "pip", version+`; echo "requests==$v"`)
			writeTool(t, dir, "npm", version+`; echo "{\"dependencies\":{\"npm\":{\"version\":\"$v\"}}}"`)
			if tc.timeout != "" {
				writeTool(t, dir, "timeout", tc.timeout)
			}
			snap, err := Capture(t.Context(), hostShell{&stubContainer{}, dir}, "container")
			if err != nil { // os-release may be missing on the test host
				t.Fatalf("capture: %+v, %v", snap, err)
			}
			for source, pkgs := range map[string][]Package{"apt": snap.APT, "pip": snap.Pip, "npm": snap.Npm} {
				if len(pkgs) != 1 || pkgs[0].Version != tc.want {
					t.Errorf("%s = %+v, want version %q", source, pkgs, tc.want)
				}
			}
		})
	}
}

// A probe killed inside the container before our own deadline would hand over
// incomplete output as a result.
func TestProbeLimitEndsAfterCallerDeadline(t *testing.T) {
	for _, left := range []time.Duration{-time.Second, 100 * time.Millisecond, 1900 * time.Millisecond, 30 * time.Second} {
		ctx, cancel := context.WithTimeout(t.Context(), left)
		seconds, err := strconv.Atoi(probeSeconds(ctx))
		cancel()
		if err != nil || time.Duration(seconds)*time.Second <= left || seconds < 1 {
			t.Errorf("%s left: limit %d s, %v", left, seconds, err)
		}
	}
}
