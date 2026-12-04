package devcontainer

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// relocationTree is a temporary stand-in for the build container: a home with
// a native CLI installed the way the vendor installer does it, an agent bin
// dir and a system bin dir.
type relocationTree struct {
	home, binDir, systemBin string
}

func newRelocationTree(t *testing.T) relocationTree {
	t.Helper()
	// Resolved, because the script compares readlink -f output against the
	// home prefix (macOS temp dirs live behind the /var symlink).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tr := relocationTree{
		home:      filepath.Join(root, "home", "agent"),
		binDir:    filepath.Join(root, "opt", "crewship", "bin"),
		systemBin: filepath.Join(root, "usr", "local", "bin"),
	}
	for _, d := range []string{filepath.Join(tr.home, ".local", "bin"), tr.binDir, tr.systemBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return tr
}

var fakeELF = append([]byte{0x7f, 'E', 'L', 'F'}, []byte("native agent CLI 2.1.335")...)

// installNative writes the vendor layout: the binary under
// ~/.local/share/<name>/versions/<v> and a ~/.local/bin link to it.
func (tr relocationTree) installNative(t *testing.T, name string, body []byte) (real, link string) {
	t.Helper()
	real = filepath.Join(tr.home, ".local", "share", name, "versions", "2.1.335")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, body, 0o755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(tr.home, ".local", "bin", name)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	return real, link
}

func (tr relocationTree) run(t *testing.T, bins ...string) string {
	t.Helper()
	path := tr.binDir + ":" + filepath.Join(tr.home, ".local", "bin") + ":" + tr.systemBin + ":/usr/bin:/bin"
	script := relocationScript(bins, tr.home, tr.binDir, tr.systemBin)
	out, err := exec.Command("/bin/sh", "-c", script, "relocate-agent-clis", path).CombinedOutput()
	if err != nil {
		t.Fatalf("relocation script failed: %v\n%s\nscript: %s", err, out, script)
	}
	return string(out)
}

func TestRelocationMovesANativeHomeCLIIntoTheAgentBinDir(t *testing.T) {
	tr := newRelocationTree(t)
	real, link := tr.installNative(t, "claude", fakeELF)
	out := tr.run(t, "claude")
	if !strings.Contains(out, "moved claude") {
		t.Fatalf("output = %q", out)
	}
	got, err := os.ReadFile(filepath.Join(tr.binDir, "claude"))
	if err != nil || !bytes.Equal(got, fakeELF) {
		t.Fatalf("agent bin copy = %q (%v)", got, err)
	}
	if info, err := os.Stat(filepath.Join(tr.binDir, "claude")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("agent bin copy mode = %v (%v)", info, err)
	}
	for _, gone := range []string{real, link} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s must be removed from the image home (err=%v)", gone, err)
		}
	}
}

func TestRelocationLinksToAnIdenticalSystemCopy(t *testing.T) {
	tr := newRelocationTree(t)
	tr.installNative(t, "claude", fakeELF)
	system := filepath.Join(tr.systemBin, "claude")
	if err := os.WriteFile(system, fakeELF, 0o755); err != nil {
		t.Fatal(err)
	}
	tr.run(t, "claude")
	target, err := os.Readlink(filepath.Join(tr.binDir, "claude"))
	if err != nil || target != system {
		t.Fatalf("agent bin entry must link to %s, got %q (%v)", system, target, err)
	}
}

func TestRelocationLeavesScriptsAndNonHomeBinariesAlone(t *testing.T) {
	tr := newRelocationTree(t)
	// An npm package's entry point is a script next to its modules.
	script := []byte("#!/usr/bin/env node\nrequire('./lib')\n")
	real, link := tr.installNative(t, "codex", script)
	// A binary outside the home is already image-resident.
	if err := os.WriteFile(filepath.Join(tr.systemBin, "droid"), fakeELF, 0o755); err != nil {
		t.Fatal(err)
	}
	if out := tr.run(t, "codex", "droid", "missing"); out != "" {
		t.Fatalf("nothing may move, output = %q", out)
	}
	for _, kept := range []string{real, link} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("%s must stay: %v", kept, err)
		}
	}
	entries, _ := os.ReadDir(tr.binDir)
	if len(entries) != 0 {
		t.Fatalf("agent bin dir must stay empty, has %v", entries)
	}
}

func TestProvision_MovesAdapterCLIsOutOfTheHomeBeforeVerification(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage}
	docker := &mockDockerClient{exitCode: 0}
	p := NewProvisioner(&mockCommitClient{}, NewInstaller(docker, testLogger()), nil, testLogger())
	if _, err := p.Provision(context.Background(), offlineBaseImage, cfg, "", WithRequiredBinaries([]string{"claude"})); err != nil {
		t.Fatal(err)
	}
	relocate, verify, checks := -1, -1, 0
	for i, command := range docker.execCreated {
		if len(command.Cmd) > 3 && command.Cmd[3] == "relocate-agent-clis" {
			if command.User != "1001:1001" {
				t.Fatalf("relocation user = %q", command.User)
			}
			relocate = i
		}
		if len(command.Cmd) > 2 && strings.Contains(command.Cmd[2], "adapter CLI not installed") {
			verify = i
			checks++
		}
	}
	if relocate < 0 || verify <= relocate || checks != 1 {
		t.Fatalf("want relocation followed by one verification, got relocate=%d verify=%d checks=%d", relocate, verify, checks)
	}
}

func TestAdapterCLIRelocationIsPartOfTheCacheKey(t *testing.T) {
	if !strings.Contains(requiredBinariesHashSalt([]string{"claude"}), agentCLIRelocationSalt) {
		t.Fatal("images built before the relocation must not be cache hits")
	}
	if requiredBinariesHashSalt(nil) != "" {
		t.Fatal("a crew without adapter CLIs keeps its cache key")
	}
}
