package devcontainer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failingDockerCLI writes a stand-in `docker` onto PATH that emits `body` on
// STDERR (where BuildKit writes its progress and its errors) and then exits
// non-zero, exactly as a real failed build does.
//
// STDERR specifically: the builder merges the child's stderr into stdout, and a
// fake that printed to stdout would pass even if that merge were removed.
func failingDockerCLI(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	payload := filepath.Join(dir, "buildkit-output")
	if err := os.WriteFile(payload, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat " + payload + " >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// builderWithCLI returns a builder wired to a stand-in docker binary and a
// discarded logger — the default-level logger is precisely the sink that swallows
// the build output today, so a test must not be able to read it from there.
func builderWithCLI(t *testing.T, bin string) *DockerBuildKitBuilder {
	t.Helper()
	b := NewDockerBuildKitBuilder(slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.bin = bin
	return b
}

// buildkitFailure is the shape of a real BuildKit failure: layer progress,
// then the failing step's own output, then the solve error. The actionable
// part is at the END, which is why the retained window is a tail.
const buildkitFailure = `#1 [internal] load build definition from Dockerfile
#1 DONE 0.0s
#2 [internal] load metadata for docker.io/library/ubuntu:22.04
#2 DONE 0.4s
#5 [2/3] RUN apt-get install -y definitely-not-a-package
#5 0.412 Reading package lists...
#5 0.688 E: Unable to locate package definitely-not-a-package
#5 ERROR: process "/bin/sh -c apt-get install -y definitely-not-a-package" did not complete successfully: exit code: 100
ERROR: failed to solve: process "/bin/sh -c apt-get install -y definitely-not-a-package" did not complete successfully: exit code: 100`

// A failed build once reported only its exit status (#1730). The output can hold
// a secret, so the error says what kind of failure it was and nothing the build
// printed.
func TestBuildFailureSaysItsKind(t *testing.T) {
	const secret = "MARK-OUTPUT-sk-ant-api03-AAAAAAAAAAAA"
	wait := buildRetryBackoff
	buildRetryBackoff = 0
	t.Cleanup(func() { buildRetryBackoff = wait })
	var noise strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&noise, "#3 sha256:%064d extracting layer %d\n", i, i)
	}
	for name, tc := range map[string]struct{ output, want string }{
		"missing package": {buildkitFailure, "exit code 1: something it needs was not found"},
		"after megabytes": {noise.String() + "#4 0.1 key=" + secret + "\nwrite /var/lib/docker/x: no space left on device\n", "exit code 1: the server does not have enough free disk space"},
		"download":        {"#4 0.1 " + secret + "\ncurl: (56) Recv failure: Connection reset by peer\n", "exit code 1: a download or a network connection failed"},
		"unknown":         {"#4 0.1 key=" + secret + "\nERROR: failed to solve: exit code: 1\n", "exit code 1: the cause is not shown because it may contain private data"},
		// A docker that dies without printing never reached a daemon.
		"silent": {"", "exit code 1: the build tool ended without any output"},
	} {
		t.Run(name, func(t *testing.T) {
			b := builderWithCLI(t, failingDockerCLI(t, tc.output))
			err := b.Build(context.Background(), stageEmptyBuildContext(t), "crewship-feat:x", nil)
			if err == nil || !strings.HasPrefix(err.Error(), "environment setup failed at step image_build, "+tc.want) {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(err.Error(), "MARK-") || strings.Contains(err.Error(), "failed to solve") {
				t.Fatalf("the error repeats the output: %v", err)
			}
		})
	}
}

// TestBuildSuccessStillReturnsNil: capturing a tail must not change the
// success path, and must not turn a clean build into an error.
func TestBuildSuccessStillReturnsNil(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '#1 DONE 0.0s' >&2\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := builderWithCLI(t, bin)

	var lines []string
	if err := b.Build(context.Background(), stageEmptyBuildContext(t), "crewship-feat:ok", func(l string) {
		lines = append(lines, l)
	}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	// onLog still gets every line — the tail is additional, not a replacement.
	if len(lines) != 1 || lines[0] != "#1 DONE 0.0s" {
		t.Errorf("onLog no longer receives the stream: %q", lines)
	}
}
