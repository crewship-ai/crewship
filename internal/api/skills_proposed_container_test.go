//go:build unix

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

// localSkillShellOps runs the container scripts with the local shell, with
// root standing in for the container's /crew/shared/.memory, so the
// fallback is tested against the real script semantics.
type localSkillShellOps struct {
	stubDockerOps
	root  string
	path  string
	users []string
	cmds  [][]string
}

func (o *localSkillShellOps) ExecAs(ctx context.Context, container, user string, cmd []string) (int, []byte, error) {
	return o.ExecWithInput(ctx, container, user, cmd, nil)
}

func (o *localSkillShellOps) ExecWithInput(ctx context.Context, _ string, user string, cmd []string, input io.Reader) (int, []byte, error) {
	o.users = append(o.users, user)
	o.cmds = append(o.cmds, cmd)
	args := append([]string(nil), cmd...)
	if len(args) > 4 && args[4] == memory.ContainerCrewMemoryRoot {
		args[4] = o.root
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	var stdout, stderr bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = input, &stdout, &stderr
	if o.path != "" {
		c.Env = append(os.Environ(), "PATH="+o.path)
	}
	err := c.Run()
	out := append(stdout.Bytes(), stderr.Bytes()...)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), out, nil
	}
	if err != nil {
		return -1, out, err
	}
	return 0, out, nil
}

// failingSkillOps answers every exec with a fixed exit code.
type failingSkillOps struct {
	stubDockerOps
	code  int
	calls int
}

func (o *failingSkillOps) ExecAs(context.Context, string, string, []string) (int, []byte, error) {
	o.calls++
	return o.code, []byte("cannot create directory"), nil
}

func (o *failingSkillOps) ExecWithInput(ctx context.Context, container, user string, cmd []string, _ io.Reader) (int, []byte, error) {
	return o.ExecAs(ctx, container, user, cmd)
}

func runningCrew(context.Context, string, string) (string, error) { return "crew-container", nil }
func stoppedCrew(context.Context, string, string) (string, error) { return "", nil }

// lockDir makes one directory unwritable for the server, as a rootless
// Podman host leaves the crew tree owned by a subordinate uid.
func lockDir(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Fatal("run as an unprivileged user: root bypasses the directory permissions this test relies on")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

// assertNoHostDetail fails when a response leaks a host path or OS error.
func assertNoHostDetail(t *testing.T, body, root string) {
	t.Helper()
	for _, leak := range []string{root, "/var/lib", "permission denied", "mkdir", ".memory"} {
		if strings.Contains(body, leak) {
			t.Fatalf("response leaks %q: %s", leak, body)
		}
	}
}

func TestSkillAuthor_RootlessHostStagesFromContainer(t *testing.T) {
	h, _, userID, wsID, crewID, slug := newSkillProposedHandlerTest(t, "rootless-crew")
	root := t.TempDir()
	h.SetStorageBasePath(root)
	lockHostMemory(t, root, crewID)
	ops := &localSkillShellOps{root: filepath.Join(t.TempDir(), ".memory")}
	h.SetContainerWriter(ops, runningCrew)

	for i, want := range []string{"skill-deploy-staging.md", "skill-deploy-staging-2.md"} {
		rr := httptest.NewRecorder()
		h.Author(rr, withWorkspaceUser(authorRequestFor(crewID, authoredSkillBody), userID, wsID, "AGENT"))
		if rr.Code != http.StatusCreated {
			t.Fatalf("author %d: status = %d, body=%s", i, rr.Code, rr.Body.String())
		}
		var got struct {
			FileName      string `json:"file_name"`
			Slug          string `json:"slug"`
			PendingReview bool   `json:"pending_review"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.FileName != want || got.Slug != "deploy-staging" || !got.PendingReview {
			t.Fatalf("author %d: response = %+v, want file %s", i, got, want)
		}
		staged, err := os.ReadFile(filepath.Join(ops.root, slug, "topics", ".proposed", want))
		if err != nil || !strings.Contains(string(staged), "name: deploy-staging") {
			t.Fatalf("container copy %s: %q %v", want, staged, err)
		}
	}
	if len(ops.users) != 2 || ops.users[0] != skillContainerUser {
		t.Fatalf("exec users = %q", ops.users)
	}
	if cmd := ops.cmds[0]; cmd[4] != memory.ContainerCrewMemoryRoot || cmd[5] != slug+"/topics/.proposed" || cmd[6] != "deploy-staging" {
		t.Fatalf("container command = %q", cmd[:7])
	}
	for _, dir := range []string{ops.root, filepath.Join(ops.root, slug), filepath.Join(ops.root, slug, "topics", ".proposed")} {
		info, err := os.Stat(dir)
		if err != nil || info.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("%s is not a setgid memory directory: %v", dir, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(ops.root, slug, "topics", ".proposed"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".skill-stage.") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestSkillContainerStagesLargeDocumentWithoutReplacingExistingEntry(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const rel = "crew/topics/.proposed"
	ops := &localSkillShellOps{root: root}
	dir := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Join(dir, "skill-large.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("Markdown with unicode: é\n", 12_000)
	name, err := execStageSkill(ctx, ops, "c", memory.ContainerCrewMemoryRoot, rel, "large", body)
	if err != nil || name != "skill-large-2.md" {
		t.Fatalf("stage large document: %q, %v", name, err)
	}
	staged, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(staged) != body {
		t.Fatalf("staged %d bytes, want %d: %v", len(staged), len(body), err)
	}
	short := []string{"sh", "-c", skillStageContainerScript, "crewship-skill-stage", root, rel, "short", "9"}
	if code, _, err := ops.ExecWithInput(ctx, "c", skillContainerUser, short, strings.NewReader("short")); err != nil || code == 0 {
		t.Fatalf("incomplete document returned exit %d: %v", code, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected just the original entry and the complete document: %v, %v", entries, err)
	}
}

func TestSkillContainerStagesWithoutLinkUtility(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the ln -T fallback targets Linux containers")
	}
	bin := t.TempDir()
	for _, name := range []string{"cat", "chmod", "ln", "mktemp", "rm", "rmdir", "wc"} {
		source, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(source, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	ops := &localSkillShellOps{root: root, path: bin}
	const rel = "crew/topics/.proposed"
	occupied := filepath.Join(root, rel, "skill-proposal.md")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	name, err := execStageSkill(t.Context(), ops, "c", memory.ContainerCrewMemoryRoot, rel, "proposal", "document")
	if err != nil || name != "skill-proposal-2.md" {
		t.Fatalf("stage with ln -T: %q, %v", name, err)
	}
	entries, err := os.ReadDir(occupied)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the existing directory received an entry: %v, %v", entries, err)
	}
}

func TestSkillAuthor_RootlessFailureHidesHostPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		wire func(h *SkillProposedHandler)
		code int
		says string
	}{
		{"no container writer", func(*SkillProposedHandler) {}, http.StatusInternalServerError, "server can't write the crew's skill storage"},
		{"crew stopped", func(h *SkillProposedHandler) { h.SetContainerWriter(&failingSkillOps{}, stoppedCrew) }, http.StatusServiceUnavailable, "crew isn't running"},
		{"container write fails", func(h *SkillProposedHandler) { h.SetContainerWriter(&failingSkillOps{code: 1}, runningCrew) }, http.StatusInternalServerError, "server can't write the crew's skill storage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, userID, wsID, crewID, _ := newSkillProposedHandlerTest(t, "denied-crew")
			root := t.TempDir()
			h.SetStorageBasePath(root)
			lockHostMemory(t, root, crewID)
			tc.wire(h)

			rr := httptest.NewRecorder()
			h.Author(rr, withWorkspaceUser(authorRequestFor(crewID, authoredSkillBody), userID, wsID, "AGENT"))
			if rr.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), "couldn't be saved for review") || !strings.Contains(rr.Body.String(), tc.says) {
				t.Fatalf("body = %s", rr.Body.String())
			}
			assertNoHostDetail(t, rr.Body.String(), root)
		})
	}
}

// An invalid document is still the agent's problem to fix, so its reason
// is returned as before and nothing reaches the container.
func TestSkillAuthor_RootlessInvalidDocumentSkipsContainer(t *testing.T) {
	h, _, userID, wsID, crewID, _ := newSkillProposedHandlerTest(t, "invalid-crew")
	root := t.TempDir()
	h.SetStorageBasePath(root)
	lockHostMemory(t, root, crewID)
	ops := &failingSkillOps{}
	h.SetContainerWriter(ops, runningCrew)

	rr := httptest.NewRecorder()
	h.Author(rr, withWorkspaceUser(authorRequestFor(crewID, `{"content":"no frontmatter here"}`), userID, wsID, "AGENT"))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "invalid SKILL.md") {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if ops.calls != 0 {
		t.Fatalf("invalid document reached the container %d times", ops.calls)
	}
}

// rootlessStagedSkill stages one skill on the host, mirrors it into the
// container view, and locks the host .proposed directory.
func rootlessStagedSkill(t *testing.T, h *SkillProposedHandler, crewID, slug, name string) (string, string, *localSkillShellOps) {
	t.Helper()
	root, fileName := stagedSkillFixture(t, crewID, slug, name)
	h.SetStorageBasePath(root)
	hostDir := hostProposedDir(t, root, crewID, slug)
	ops := &localSkillShellOps{root: filepath.Join(t.TempDir(), ".memory")}
	containerDir := filepath.Join(ops.root, slug, "topics", ".proposed")
	if err := os.MkdirAll(containerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(hostDir, fileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, fileName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	lockDir(t, hostDir)
	h.SetContainerWriter(ops, runningCrew)
	return root, fileName, ops
}

func reviewRequest(t *testing.T, crewID, fileName, userID, wsID string) *http.Request {
	t.Helper()
	body, _ := json.Marshal(approveBody{CrewID: crewID, FileName: fileName})
	return withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/skills/proposed/review", bytes.NewReader(body)), userID, wsID, "OWNER")
}

func TestSkillProposed_RootlessApproveRemovesStagedFileFromContainer(t *testing.T) {
	h, db, userID, wsID, crewID, slug := newSkillProposedHandlerTest(t, "rootless-approve")
	root, fileName, ops := rootlessStagedSkill(t, h, crewID, slug, "rootless-approval")

	rr := httptest.NewRecorder()
	h.Approve(rr, reviewRequest(t, crewID, fileName, userID, wsID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		SkillID string `json:"skill_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.SkillID == "" {
		t.Fatalf("response %s: %v", rr.Body.String(), err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM skills WHERE id = ?`, resp.SkillID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("imported skill rows = %d, %v", count, err)
	}
	if len(ops.cmds) != 1 || ops.users[0] != skillContainerUser || ops.cmds[0][4] != memory.ContainerCrewMemoryRoot || ops.cmds[0][6] != fileName {
		t.Fatalf("container removal = %q as %q", ops.cmds, ops.users)
	}
	if _, err := os.Lstat(filepath.Join(ops.root, slug, "topics", ".proposed", fileName)); !os.IsNotExist(err) {
		t.Fatalf("staged file still present in the container view: %v", err)
	}
	assertNoHostDetail(t, rr.Body.String(), root)
}

func TestSkillProposed_RootlessRejectRemovesStagedFileFromContainer(t *testing.T) {
	h, _, userID, wsID, crewID, slug := newSkillProposedHandlerTest(t, "rootless-reject")
	_, fileName, ops := rootlessStagedSkill(t, h, crewID, slug, "rootless-rejection")

	rr := httptest.NewRecorder()
	h.Reject(rr, reviewRequest(t, crewID, fileName, userID, wsID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Removed bool `json:"removed"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || !resp.Removed {
		t.Fatalf("response %s: %v", rr.Body.String(), err)
	}
	if _, err := os.Lstat(filepath.Join(ops.root, slug, "topics", ".proposed", fileName)); !os.IsNotExist(err) {
		t.Fatalf("staged file still present in the container view: %v", err)
	}

	// A second reject finds nothing to remove and stays idempotent.
	rr = httptest.NewRecorder()
	h.Reject(rr, reviewRequest(t, crewID, fileName, userID, wsID))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"removed":false`) {
		t.Fatalf("second reject: %d %s", rr.Code, rr.Body.String())
	}
}

func TestSkillProposed_RootlessRejectFailureHidesHostPath(t *testing.T) {
	h, _, userID, wsID, crewID, slug := newSkillProposedHandlerTest(t, "rootless-stopped")
	root, fileName, _ := rootlessStagedSkill(t, h, crewID, slug, "stopped-crew-skill")
	h.SetContainerWriter(&failingSkillOps{}, stoppedCrew)

	rr := httptest.NewRecorder()
	h.Reject(rr, reviewRequest(t, crewID, fileName, userID, wsID))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "couldn't be rejected because the crew isn't running") {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	assertNoHostDetail(t, rr.Body.String(), root)
}

func TestExecSkillContainerRefusesUnsafeInput(t *testing.T) {
	ops := &failingSkillOps{}
	ctx := context.Background()
	for _, tc := range []struct{ rel, slug, body string }{
		{"../x/topics/.proposed", "ok", "x"},
		{"/abs/topics/.proposed", "ok", "x"},
		{"crew//.proposed", "ok", "x"},
		{"crew/topics/.proposed", "a/b", "x"},
		{"crew/topics/.proposed", "..", "x"},
		{"crew/topics/.proposed", "ok", "a\x00b"},
	} {
		if _, err := execStageSkill(ctx, ops, "c", memory.ContainerCrewMemoryRoot, tc.rel, tc.slug, tc.body); err == nil {
			t.Errorf("stage accepted rel=%q slug=%q", tc.rel, tc.slug)
		}
	}
	for _, name := range []string{"../skill-x.md", "skill-x.txt", "other.md"} {
		if _, err := execRemoveStagedSkill(ctx, ops, "c", memory.ContainerCrewMemoryRoot, "crew/topics/.proposed", name); err == nil {
			t.Errorf("remove accepted %q", name)
		}
	}
	if ops.calls != 0 {
		t.Fatalf("unsafe input reached the container %d times", ops.calls)
	}
}

// A symlinked directory in the crew tree is refused, never followed, by
// both scripts.
func TestSkillContainerScriptsRefuseSymlinkedDirectory(t *testing.T) {
	ops := &localSkillShellOps{root: filepath.Join(t.TempDir(), ".memory")}
	if err := os.MkdirAll(ops.root, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ops.root, "crew")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := execStageSkill(ctx, ops, "c", memory.ContainerCrewMemoryRoot, "crew/topics/.proposed", "x", "body"); err == nil || !strings.Contains(err.Error(), "exited 3") {
		t.Fatalf("stage through a symlink: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(outside, "topics", ".proposed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "topics", ".proposed", "skill-x.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := execRemoveStagedSkill(ctx, ops, "c", memory.ContainerCrewMemoryRoot, "crew/topics/.proposed", "skill-x.md"); err == nil || !strings.Contains(err.Error(), "exited 3") {
		t.Fatalf("remove through a symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "topics", ".proposed", "skill-x.md")); err != nil {
		t.Fatalf("file outside the tree was touched: %v", err)
	}
}

func TestRemoveStagedRefusesUnsafeNames(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "skill-outside.md")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	h := &SkillProposedHandler{}
	for _, name := range []string{"../skill-outside.md", "skill-a/../../skill-outside.md", "notes.md", ""} {
		removed, err := h.removeStaged(context.Background(), proposedLocation{dir: dir}, name)
		if err == nil || removed {
			t.Fatalf("removeStaged(%q) = %v, %v; want a refusal", name, removed, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("file outside the staging folder was touched: %v", err)
	}
}
