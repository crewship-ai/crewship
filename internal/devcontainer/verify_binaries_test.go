package devcontainer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The recorder turns the check into a RUN layer that names the binaries and
// runs as the agent user with the tool dirs on PATH.
func TestVerifyBinariesResolve_RecordedAsBuildLayer(t *testing.T) {
	rec := &dockerfileRecorder{}
	if err := VerifyBinariesResolve(context.Background(), "", []string{"claude", "codex"}, "", rec.exec); err != nil {
		t.Fatal(err)
	}
	if len(rec.groups) != 1 || rec.groups[0].user != "1001:1001" {
		t.Fatalf("expected one agent-user group, got %+v", rec.groups)
	}
	line := strings.Join(rec.groups[0].cmds, "\n")
	for _, want := range []string{"command -v", "claude", "codex", "/opt/mise/data/shims", "/opt/crewship/bin", ":$PATH", "adapter CLI not installed"} {
		if !strings.Contains(line, want) {
			t.Errorf("recorded step lacks %q:\n%s", want, line)
		}
	}
	// Nothing to verify records nothing.
	empty := &dockerfileRecorder{}
	if err := VerifyBinariesResolve(context.Background(), "", nil, "", empty.exec); err != nil || len(empty.groups) != 0 {
		t.Errorf("empty list must be a no-op: err=%v groups=%+v", err, empty.groups)
	}
}

// A real exec that exits non-zero fails provisioning with the check named;
// an exec transport error is reported as such.
func TestVerifyBinariesResolve_ExecOutcomes(t *testing.T) {
	failing := func(_ context.Context, _ string, _ []string, _ string, _ []string) (string, int, error) {
		return "crewship: adapter CLI not installed in this image: claude (PATH=/usr/bin)", 1, nil
	}
	err := VerifyBinariesResolve(context.Background(), "c1", []string{"claude"}, "/x/bin:${containerEnv:PATH}", failing)
	if err == nil || !strings.Contains(err.Error(), "agent_cli_check, exit code 1") || strings.Contains(err.Error(), "PATH=") {
		t.Errorf("expected a failure naming the check only, got %v", err)
	}
	broken := func(_ context.Context, _ string, _ []string, _ string, _ []string) (string, int, error) {
		return "", 0, errors.New("docker exec: connection refused")
	}
	err = VerifyBinariesResolve(context.Background(), "c1", []string{"claude"}, "", broken)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("expected the transport error, got %v", err)
	}
	ok := func(_ context.Context, _ string, _ []string, _ string, _ []string) (string, int, error) {
		return "", 0, nil
	}
	if err := VerifyBinariesResolve(context.Background(), "c1", []string{"claude"}, "", ok); err != nil {
		t.Errorf("expected success, got %v", err)
	}
}

// The aggregated PATH is searched, with the devcontainer reference turned
// into the shell's own $PATH.
func TestVerifyBinariesResolve_UsesAggregatedPath(t *testing.T) {
	rec := &dockerfileRecorder{}
	if err := VerifyBinariesResolve(context.Background(), "", []string{"claude"}, "/usr/local/py-utils/bin:/opt/mise/data/shims:${containerEnv:PATH}", rec.exec); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(rec.groups[0].cmds, "\n")
	if !strings.Contains(line, `export PATH="/usr/local/py-utils/bin:/opt/mise/data/shims:$PATH"`) {
		t.Errorf("aggregated PATH not used:\n%s", line)
	}
}

// Run the recorded build gate against synthetic CLIs: mere presence of an
// old binary must not mark a V2 image ready. No Docker or provider calls.
func TestVerifyBinariesResolveOpenCodeMajor(t *testing.T) {
	for _, version := range []string{"1.19.5", "opencode v1.19.5", "2.5.1", "opencode v2.5.1", "2.5.1\nextra output"} {
		t.Run(strings.ReplaceAll(version, "\n", "_"), func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "opencode")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' '"+version+"'\n"), 0700); err != nil {
				t.Fatal(err)
			}
			run := func(ctx context.Context, _ string, args []string, _ string, _ []string) (string, int, error) {
				cmd := exec.CommandContext(ctx, args[0], args[1:]...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					var exited *exec.ExitError
					if errors.As(err, &exited) {
						return string(out), exited.ExitCode(), nil
					}
					return string(out), -1, err
				}
				return string(out), 0, nil
			}
			err := VerifyBinariesResolve(t.Context(), "", []string{"opencode"}, dir+":/usr/bin:/bin", run)
			if (err == nil) != (version == "2.5.1" || version == "opencode v2.5.1") {
				t.Fatalf("version %q: %v", version, err)
			}
		})
	}
}
