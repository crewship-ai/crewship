package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

// crewContainerPath maps storage keys to in-container paths and the fence each
// write must resolve inside — pinned as a pure unit so the byte-for-byte
// mapping the replay relies on can't drift.
//
// The /output rows are the #922 gap that made chat attachments impossible:
// this used to answer "not replayable" for every key in the agent tree, so the
// container fallback was unreachable code for them.
func TestCrewContainerPath(t *testing.T) {
	cases := []struct {
		name            string
		crewID, key     string
		want, wantFence string
		ok              bool
	}{
		{"shared file", "c1", "crews/c1/shared/scripts/x.sh", "/crew/shared/scripts/x.sh", "/crew/shared", true},
		{"shared root", "c1", "crews/c1/shared", "/crew/shared", "/crew/shared", true},
		{"chat attachment", "c1", "c1/alex/attachments/chat-7/book.xlsx", "/output/alex/attachments/chat-7/book.xlsx", "/output", true},
		{"agent output file", "c1", "c1/report.txt", "/output/report.txt", "/output", true},
		{"output tree root is not a file", "c1", "c1", "", "", false},
		{"other crew's shared tree", "c1", "crews/c2/shared/x.sh", "", "", false},
		{"outside the shared subtree", "c1", "crews/c1/notshared/x.sh", "", "", false},
		{"other crew's output tree", "c1", "c2/report.txt", "", "", false},
		{"unsafe crew id", "../etc", "../etc/x", "", "", false},
		{"empty crew id", "", "/x", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, fence, ok := crewContainerPath(tc.crewID, tc.key)
			if ok != tc.ok || got != tc.want || fence != tc.wantFence {
				t.Errorf("crewContainerPath(%q,%q) = (%q,%q,%v), want (%q,%q,%v)",
					tc.crewID, tc.key, got, fence, ok, tc.want, tc.wantFence, tc.ok)
			}
		})
	}
}

// permOverwriteStorage delegates to a real localfs but forces an EACCES on
// Write for one key — reproducing the #922 ownership handoff (the bind source
// is chowned to the container UID 1001 after provisioning, so the server UID
// can no longer overwrite it host-side) without needing root to chown.
type permOverwriteStorage struct {
	provider.StorageProvider
	failKey string
}

func (p *permOverwriteStorage) Write(ctx context.Context, path string, r io.Reader) error {
	if path == p.failKey {
		return &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
	}
	return p.StorageProvider.Write(ctx, path, r)
}

// zeroReader yields an endless stream of NUL bytes — used to synthesize an
// oversized body without allocating it.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// countingStorage records how many bytes each Write streamed, proving the
// /output path streams the body straight through (no cap, no buffering).
type countingStorage struct {
	provider.StorageProvider
	wrote int64
}

func (c *countingStorage) Write(_ context.Context, _ string, r io.Reader) error {
	n, err := io.Copy(io.Discard, r)
	c.wrote = n
	return err
}

// TestHandleFileSave_SharedOverCapReturns413: a shared-tree write bigger than
// the buffer cap is rejected with 413 (the cap only exists because shared
// writes are buffered for a possible container replay).
func TestHandleFileSave_SharedOverCapReturns413(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	s := newContainerFallbackServer(t, base, &recordingContainer{mockContainer: &mockContainer{}})

	body := io.LimitReader(zeroReader{}, maxCrewFileSaveBytes+1)
	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/big.bin", body)
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized shared write: status = %d, want 413, body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleFileSave_OutputStreamsUncapped: an agent /output write is NOT
// buffered or capped — it streams straight to storage even past the shared cap.
func TestHandleFileSave_OutputStreamsUncapped(t *testing.T) {
	cs := &countingStorage{}
	s := newContainerFallbackServer(t, cs, &recordingContainer{mockContainer: &mockContainer{}})

	size := maxCrewFileSaveBytes + 4096 // over the shared cap on purpose
	body := io.LimitReader(zeroReader{}, size)
	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=crewX/report.bin", body)
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("output write: status = %d, want 200 (uncapped stream), body=%s", rec.Code, rec.Body.String())
	}
	if cs.wrote != size {
		t.Errorf("streamed %d bytes to /output, want %d (must not be capped/buffered)", cs.wrote, size)
	}
}

// recordingContainer captures the Exec the save fallback routes through it.
type recordingContainer struct {
	*mockContainer
	gotCfg   provider.ExecConfig
	gotStdin []byte
	exitCode int
	execErr  error
}

func (c *recordingContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if c.execErr != nil {
		return nil, c.execErr
	}
	c.gotCfg = cfg
	if cfg.Stdin != nil {
		c.gotStdin, _ = io.ReadAll(cfg.Stdin)
	}
	return &provider.ExecResult{ExecID: "e1", Reader: io.NopCloser(strings.NewReader(""))}, nil
}

func (c *recordingContainer) ExecInspect(_ context.Context, _ string) (bool, int, error) {
	return false, c.exitCode, nil
}

func newContainerFallbackServer(t *testing.T, stor provider.StorageProvider, ctr provider.ContainerProvider) *Server {
	t.Helper()
	cfg := config.Default()
	cfg.Auth.JWTSecret = "test-secret-for-files-container-32ch"
	logger := logging.New("error", "json", nil)
	db := openTestDB(t)
	// crews.workspace_id REFERENCES workspaces(id), so ws1 has to exist first.
	// It did not need to before: openTestDB used to pass `_foreign_keys=on`,
	// which modernc.org/sqlite does not recognise (it wants
	// `_pragma=foreign_keys(on)`), so this package ran with foreign keys OFF
	// and this crew dangled off a workspace that was never created.
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?,?,?)`,
		"ws1", "WS1", "ws1"); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES (?,?,?,?)`,
		"crewX", "ws1", "CrewX", "crewx-slug"); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
	s := newServerForTest(t, cfg, logger, &Deps{Storage: stor, Container: ctr, DB: db})
	t.Cleanup(s.StopBackground)
	s.startedAt = time.Now()
	return s
}

// TestHandleFileSave_OverwriteRoutesThroughContainer is the #922 regression:
// when the host-side overwrite fails with EACCES (bind source owned by the
// crew's UID 1001), the save must re-route through the container as 1001 and
// return 200 — not the old 500.
func TestHandleFileSave_OverwriteRoutesThroughContainer(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	key := "crews/crewX/shared/scripts/parse_check.sh"
	stor := &permOverwriteStorage{StorageProvider: base, failKey: key}
	ctr := &recordingContainer{mockContainer: &mockContainer{}}
	s := newContainerFallbackServer(t, stor, ctr)

	body := "echo updated\n"
	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/scripts/parse_check.sh",
		strings.NewReader(body))
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("overwrite via container: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// The write must have gone through the container as the tree owner.
	if ctr.gotCfg.User != "1001:1001" {
		t.Errorf("exec User = %q, want 1001:1001", ctr.gotCfg.User)
	}
	if got := string(ctr.gotStdin); got != body {
		t.Errorf("exec stdin = %q, want %q", got, body)
	}
	// The container-absolute destination must be passed via env, not argv.
	var dest string
	for _, e := range ctr.gotCfg.Env {
		if strings.HasPrefix(e, "DEST=") {
			dest = strings.TrimPrefix(e, "DEST=")
		}
	}
	if dest != "/crew/shared/scripts/parse_check.sh" {
		t.Errorf("DEST env = %q, want /crew/shared/scripts/parse_check.sh", dest)
	}
	// The in-container script must fence the resolved dir to /crew/shared
	// (defence-in-depth against a symlink planted inside the shared tree).
	// The fence root travels in the environment beside DEST, so the same
	// script can serve the /output tree without string-building a command.
	script := strings.Join(ctr.gotCfg.Cmd, " ")
	if !strings.Contains(script, "realpath") || !strings.Contains(script, `"$FENCE"`) {
		t.Errorf("container script missing realpath fence: %q", script)
	}
	var fence string
	for _, e := range ctr.gotCfg.Env {
		if strings.HasPrefix(e, "FENCE=") {
			fence = strings.TrimPrefix(e, "FENCE=")
		}
	}
	if fence != "/crew/shared" {
		t.Errorf("FENCE env = %q, want /crew/shared", fence)
	}
}

// TestHandleFileSave_UnchangedSharedIsNoOp is the #931 fix: re-delivering
// BYTE-IDENTICAL content to a shared file must short-circuit as a no-op —
// never touching the container — so an unchanged apply/redelivery succeeds even
// on a STOPPED crew (where the container route would otherwise 409). Setup: the
// host Write fails EACCES and the container is down; only the content-equality
// short-circuit can make this a 200.
func TestHandleFileSave_UnchangedSharedIsNoOp(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	key := "crews/crewX/shared/scripts/parse_check.sh"
	content := "echo hi\n"
	if err := base.Write(context.Background(), key, strings.NewReader(content)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stor := &permOverwriteStorage{StorageProvider: base, failKey: key}
	ctr := &recordingContainer{mockContainer: &mockContainer{}, execErr: errors.New("container not running")}
	s := newContainerFallbackServer(t, stor, ctr)

	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/scripts/parse_check.sh",
		strings.NewReader(content)) // identical bytes
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unchanged redelivery on stopped crew: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "container") {
		t.Errorf("no-op should not mention the container: %s", rec.Body.String())
	}
	if ctr.gotStdin != nil {
		t.Errorf("no-op must not route through the container (exec was called)")
	}
}

// TestHandleFileSave_ChangedSharedIsStagedOnStoppedCrew guards the gate from
// the other side: a CHANGED file on a stopped crew is not short-circuited as
// unchanged. It is accepted and staged — an idle crew is the usual case — and
// says so with status "staged"; the old content stays in the tree until the
// crew runtime comes up and the staged copy is delivered.
func TestHandleFileSave_ChangedSharedIsStagedOnStoppedCrew(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	key := "crews/crewX/shared/scripts/parse_check.sh"
	if err := base.Write(context.Background(), key, strings.NewReader("echo OLD\n")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stor := &permOverwriteStorage{StorageProvider: base, failKey: key}
	ctr := &recordingContainer{mockContainer: &mockContainer{}, execErr: errors.New("container not running")}
	s := newContainerFallbackServer(t, stor, ctr)

	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/scripts/parse_check.sh",
		strings.NewReader("echo NEW\n")) // changed bytes
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"staged"`) {
		t.Fatalf("changed content on stopped crew: status = %d, want 200 staged, body=%s", rec.Code, rec.Body.String())
	}
	staged, err := base.Read(context.Background(), ".staged-uploads/crewX/.crew-shared/scripts/parse_check.sh")
	if err != nil {
		t.Fatalf("staged copy: %v", err)
	}
	b, _ := io.ReadAll(staged)
	staged.Close()
	if string(b) != "echo NEW\n" {
		t.Errorf("staged copy = %q", b)
	}

	// The download returns the accepted version, and the listing marks it pending.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/crews/crewX/files/download?path=shared/scripts/parse_check.sh", nil)
	req.SetPathValue("id", "crewX")
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Body.String() != "echo NEW\n" {
		t.Errorf("download while staged = %q, want the staged version", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/crews/crewX/files?subdir=shared/scripts", nil)
	req.SetPathValue("id", "crewX")
	s.ipcMux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"pending":true`) || strings.Count(rec.Body.String(), "parse_check.sh\"") != 2 {
		t.Errorf("listing should show the file once, pending: %s", rec.Body.String())
	}
}

// TestHandleFileSave_NewSharedFileOnStoppedCrewIsStaged: a NEW file in the
// shared tree of an idle crew is accepted too.
func TestHandleFileSave_NewSharedFileOnStoppedCrewIsStaged(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	key := "crews/crewX/shared/scripts/parse_check.sh"
	stor := &permOverwriteStorage{StorageProvider: base, failKey: key}
	ctr := &recordingContainer{mockContainer: &mockContainer{}, execErr: errors.New("container not running")}
	s := newContainerFallbackServer(t, stor, ctr)

	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/scripts/parse_check.sh",
		strings.NewReader("x"))
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"staged"`) {
		t.Fatalf("container-down write: status = %d, want 200 staged, body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleFileSave_OverwriteNonzeroExit: a failed container write (non-zero
// exit) must surface as an error, not a false 200.
func TestHandleFileSave_OverwriteNonzeroExit(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	key := "crews/crewX/shared/scripts/parse_check.sh"
	stor := &permOverwriteStorage{StorageProvider: base, failKey: key}
	ctr := &recordingContainer{mockContainer: &mockContainer{}, exitCode: 1}
	s := newContainerFallbackServer(t, stor, ctr)

	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path=shared/scripts/parse_check.sh",
		strings.NewReader("x"))
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("non-zero container exit must not report success (got 200)")
	}
}
