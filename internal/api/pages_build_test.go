package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pagebuild"
	"github.com/crewship-ai/crewship/internal/pages"
)

type testPageBuilder struct {
	calls   atomic.Int32
	release chan struct{}
	fail    bool
}

func (b *testPageBuilder) Build(ctx context.Context, p *pages.SourceProject) (*pagebuild.Artifact, error) {
	b.calls.Add(1)
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.fail {
		return nil, errors.New("typecheck failed")
	}
	return &pagebuild.Artifact{Format: pagebuild.ArtifactFormat, JavaScript: "document.body.dataset.ready='yes'", CSS: "body{color:blue}", Toolchain: "test"}, nil
}
func buildRequest(t *testing.T, h *PageHandler, method, path, ws, user, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := pagesRequest(t, method, path, ws, user, role, body)
	r.SetPathValue("slug", "health")
	w := httptest.NewRecorder()
	if method == "POST" {
		h.BuildProject(w, r)
	} else {
		h.GetProjectPreview(w, r)
	}
	return w
}
func awaitPageBuild(t *testing.T, h *PageHandler, state string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var got string
		_ = h.db.QueryRow(`SELECT state FROM page_project_builds LIMIT 1`).Scan(&got)
		if got == state {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("build never reached %s", state)
}
func TestPageBuildLifecycleRBACAndRevision(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	worker := &testPageBuilder{release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-worker.release:
		default:
			close(worker.release)
		}
	})
	h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
	pagesCreate(t, h, ws, user, "health")
	if w := projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	for _, method := range []string{"POST", "GET"} {
		if w := buildRequest(t, h, method, "/", ws, "other", "MEMBER", `{"expected_revision":1}`); w.Code != 404 {
			t.Fatalf("unauthorized %s: %d", method, w.Code)
		}
		if w := buildRequest(t, h, method, "/", "other-workspace", user, "OWNER", `{"expected_revision":1}`); w.Code != 404 {
			t.Fatalf("cross workspace %s: %d", method, w.Code)
		}
	}
	if w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":2}`); w.Code != 409 {
		t.Fatalf("stale build %d", w.Code)
	}
	w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	if w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`); w.Code != 429 {
		t.Fatalf("concurrent build %d", w.Code)
	}
	// Source edits during a build cannot silently replace that build's input.
	if w := projectPut(t, h, ws, user, "OWNER", "health", 1, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	close(worker.release)
	awaitPageBuild(t, h, "ready")
	w = buildRequest(t, h, "GET", "/", ws, user, "OWNER", "")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var got struct {
		Revision int64               `json:"revision"`
		Build    pageBuildRecord     `json:"build"`
		Artifact *pagebuild.Artifact `json:"artifact"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.Build.SourceRevision != 1 || got.Artifact == nil || got.Artifact.JavaScript == "" {
		t.Fatalf("preview lost revision/artifact: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("preview may be cached")
	}
	if worker.calls.Load() != 1 {
		t.Fatal("duplicate build executed")
	}
}
func TestPageBuildFailureAndRestartRecovery(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	h.SetBuildWorker(&testPageBuilder{fail: true}, &pagebuild.Store{Directory: t.TempDir()})
	pagesCreate(t, h, ws, user, "health")
	if w := projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`); w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	awaitPageBuild(t, h, "failed")
	w := buildRequest(t, h, "GET", "/", ws, user, "OWNER", "")
	if !strings.Contains(w.Body.String(), "typecheck failed") || strings.Contains(w.Body.String(), `"artifact":`) {
		t.Fatal(w.Body.String())
	}
	if _, err := h.db.Exec(`UPDATE page_project_builds SET state='running'`); err != nil {
		t.Fatal(err)
	}
	if err := h.recoverPageBuilds(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitPageBuild(t, h, "interrupted")
}

func TestPageRuntimeOnlyConfiguredHost(t *testing.T) {
	h := &PageHandler{pageRuntimeOrigin: "https://pages.example.net", pageStudioOrigin: "https://studio.example.com"}
	for _, host := range []string{"studio.example.com", "pages.example.net"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "https://"+host+pagebuild.RuntimePath, nil)
		h.PageRuntime(w, r)
		if host == "studio.example.com" {
			if w.Code != 404 {
				t.Fatalf("Studio host served runtime: %d", w.Code)
			}
		} else if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors https://studio.example.com") {
			t.Fatalf("runtime response %d: %v", w.Code, w.Header())
		}
	}
}

func TestPageBuildCompilerErrorSurvivesMaintenanceAndCompletedBuildWaits(t *testing.T) {
	for _, failed := range []bool{true, false} {
		t.Run(map[bool]string{true: "compiler error", false: "completed artifact"}[failed], func(t *testing.T) {
			h, _, _, ws, user := newPagesFixture(t)
			h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
			worker := &testPageBuilder{fail: failed, release: make(chan struct{})}
			h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
			pagesCreate(t, h, ws, user, "health")
			if w := projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			if w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`); w.Code != 202 {
				t.Fatal(w.Body.String())
			}
			release, err := h.projectStore.Lease(context.Background(), ws, true)
			if err != nil {
				close(worker.release)
				t.Fatal(err)
			}
			defer release()
			close(worker.release)
			if failed {
				awaitPageBuild(t, h, "failed")
				var message string
				if err := h.db.QueryRow(`SELECT error FROM page_project_builds`).Scan(&message); err != nil || !strings.Contains(message, "typecheck failed") {
					t.Fatalf("compiler diagnostic lost: %s %v", message, err)
				}
			} else {
				time.Sleep(100 * time.Millisecond)
				var state string
				if err := h.db.QueryRow(`SELECT state FROM page_project_builds`).Scan(&state); err != nil || state != "running" {
					t.Fatalf("completed build discarded during maintenance: %s %v", state, err)
				}
				release()
				awaitPageBuild(t, h, "ready")
			}
		})
	}
}

func TestPageBuildRetriesOnlyResult(t *testing.T) {
	for _, state := range []string{"ready", "failed"} {
		t.Run(state, func(t *testing.T) {
			h, _, _, ws, user := newPagesFixture(t)
			h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
			worker := &testPageBuilder{fail: state == "failed"}
			h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
			pagesCreate(t, h, ws, user, "health")
			if w := projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			// FAIL retains the captured first attempt without applying the UPDATE.
			mustExec(t, h.db, `CREATE TABLE first_attempt AS SELECT * FROM page_project_builds WHERE 0`)
			mustExec(t, h.db, `CREATE TRIGGER fail_first BEFORE UPDATE ON page_project_builds WHEN NOT EXISTS (SELECT 1 FROM first_attempt)
 BEGIN INSERT INTO first_attempt(id,state,error,artifact_digest,completed_at) VALUES(NEW.id,NEW.state,NEW.error,NEW.artifact_digest,NEW.completed_at);
 SELECT RAISE(FAIL,'temporary write failure'); END`)
			if w := buildRequest(t, h, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`); w.Code != 202 {
				t.Fatal(w.Body.String())
			}
			awaitPageBuild(t, h, state)
			var same int
			if err := h.db.QueryRow(`SELECT count(*) FROM first_attempt f JOIN page_project_builds b USING(id,state,completed_at) WHERE b.artifact_digest IS f.artifact_digest AND b.error IS f.error`).Scan(&same); err != nil || same != 1 || worker.calls.Load() != 1 {
				t.Fatalf("same result %d, builds %d, error %v", same, worker.calls.Load(), err)
			}
		})
	}
}

func TestPageBuildIsolatesUnwritableResult(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	const other = "second-workspace"
	mustExec(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES(?,'Second','second')`, other)
	mustExec(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m2',?,?,'OWNER')`, other, user)
	mustExec(t, h.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('other-lookout',?,'Lookout','lookout')`, other)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	worker := &testPageBuilder{release: make(chan struct{})}
	h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	h.builds.resultCtx = ctx
	for _, space := range []string{ws, other} {
		pagesCreate(t, h, space, user, "health")
		if w := projectPut(t, h, space, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	request := func(space, key string) *httptest.ResponseRecorder {
		r := pagesRequest(t, "POST", "/", space, user, "OWNER", `{"expected_revision":1}`)
		r.SetPathValue("slug", "health")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		h.BuildProject(w, r)
		return w
	}
	start := func(space string) string {
		t.Helper()
		w := request(space, "attempt")
		var job pageBuildRecord
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
			t.Fatalf("start %s: %d %s", space, w.Code, w.Body)
		}
		return job.ID
	}
	a := start(ws)
	mustExec(t, h.db, `CREATE TABLE blocked_build(id TEXT)`)
	mustExec(t, h.db, `INSERT INTO blocked_build VALUES(?)`, a)
	mustExec(t, h.db, `CREATE TRIGGER blocked_result BEFORE UPDATE ON page_project_builds WHEN OLD.id IN (SELECT id FROM blocked_build) BEGIN SELECT RAISE(FAIL,'blocked result'); END`)
	close(worker.release)
	wait := func(check func() bool) {
		deadline := time.Now().Add(4 * time.Second)
		for !check() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(func() bool { return len(h.builds.slot) == 0 })
	if len(h.builds.slot) != 0 {
		t.Fatal("compiler still busy")
	}
	if w := request(ws, "different"); w.Code != 429 || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), "still being saved") {
		t.Fatalf("new build while saving: %d %s", w.Code, w.Body)
	}
	if got := start(ws); got != a || worker.calls.Load() != 1 {
		t.Fatalf("replay while saving: got %s, want %s", got, a)
	}
	b := start(other)
	state := func(id string) string {
		var s string
		if err := h.db.QueryRow("SELECT state FROM page_project_builds WHERE id=?", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	wait(func() bool { return state(b) == "ready" })
	if state(b) != "ready" || state(a) != "running" || worker.calls.Load() != 2 {
		t.Fatal("result retries interfered with another workspace")
	}
	stop()
	mustExec(t, h.db, `UPDATE page_project_builds SET state='running' WHERE id=?`, b)
	if err := h.recoverPageBuilds(t.Context()); err != nil || state(b) != "interrupted" || state(a) != "running" {
		t.Fatalf("restart recovery failed: %v", err)
	}
	mustExec(t, h.db, `DROP TRIGGER blocked_result`)
	if err := h.recoverPageBuilds(t.Context()); err != nil || state(a) != "interrupted" {
		t.Fatalf("remaining row: %v", err)
	}
}

type distinctPageBuilder struct{ testPageBuilder }

func (b *distinctPageBuilder) Build(ctx context.Context, p *pages.SourceProject) (*pagebuild.Artifact, error) {
	a, err := b.testPageBuilder.Build(ctx, p)
	if err == nil && b.calls.Load() > 1 {
		a.CSS = "body{color:red}"
	}
	return a, err
}

func TestPageBuildRetryAllowsWorkspaceRetention(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	worker := &distinctPageBuilder{testPageBuilder{release: make(chan struct{})}}
	h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	h.builds.resultCtx = ctx
	for _, slug := range []string{"health", "second"} {
		pagesCreate(t, h, ws, user, slug)
		if w := projectPut(t, h, ws, user, "OWNER", slug, 0, projectTestSource()); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	start := func(slug string) string {
		t.Helper()
		r := pagesRequest(t, "POST", "/", ws, user, "OWNER", `{"expected_revision":1}`)
		r.SetPathValue("slug", slug)
		w := httptest.NewRecorder()
		parent, done := context.WithTimeout(r.Context(), 5*time.Second)
		defer done()
		h.BuildProject(w, r.WithContext(parent))
		var job pageBuildRecord
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
			t.Fatalf("start %s: %d %s", slug, w.Code, w.Body)
		}
		return job.ID
	}
	a := start("health")
	mustExec(t, h.db, `CREATE TABLE blocked_build(id TEXT)`)
	mustExec(t, h.db, `INSERT INTO blocked_build VALUES(?)`, a)
	mustExec(t, h.db, `CREATE TRIGGER blocked_result BEFORE UPDATE ON page_project_builds WHEN OLD.id IN (SELECT id FROM blocked_build) BEGIN SELECT RAISE(FAIL,'blocked result'); END`)
	close(worker.release)
	waitIdle := func() {
		deadline := time.Now().Add(5 * time.Second)
		for len(h.builds.slot) != 0 {
			if time.Now().After(deadline) {
				t.Fatal("compiler slot remained busy")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitIdle()
	artifact, _ := (&testPageBuilder{}).Build(ctx, nil)
	_, digest, err := artifact.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pageArtifacts.Get(ctx, ws, digest); err != nil {
		t.Fatal(err)
	}
	// Two draft revisions plus 190 older entries force retention on admission.
	mustExec(t, h.db, `WITH RECURSIVE seq(n) AS (VALUES(2) UNION ALL SELECT n+1 FROM seq WHERE n<191)
		INSERT INTO page_project_revisions(page_id,revision,source_digest,created_at,git_commit,spec_json)
		SELECT v.page_id,n,v.source_digest,v.created_at,v.git_commit,v.spec_json FROM page_project_revisions v CROSS JOIN seq
		WHERE v.revision=1 AND v.page_id=(SELECT page_id FROM page_project_builds WHERE id=?)`, a)
	b := start("second")
	waitIdle()
	var state string
	if err := h.db.QueryRow("SELECT state FROM page_project_builds WHERE id=?", b).Scan(&state); err != nil || state != "ready" {
		t.Fatalf("second build: %s %v", state, err)
	}
	if _, err := h.pageArtifacts.Get(ctx, ws, digest); err == nil {
		t.Fatal("unreferenced artifact survived retention")
	}
	mustExec(t, h.db, `DROP TRIGGER blocked_result`)
	deadline := time.Now().Add(12 * time.Second)
	for {
		var absent bool
		if err := h.db.QueryRow("SELECT state,artifact_digest IS NULL FROM page_project_builds WHERE id=?", a).Scan(&state, &absent); err != nil {
			t.Fatal(err)
		}
		if state == "failed" && absent {
			break
		}
		if state != "running" || time.Now().After(deadline) {
			t.Fatalf("pruned build: state=%s digest absent=%t", state, absent)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRecoverPageBuildsShutdownDrainsPendingRetry(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	h.SetBuildWorker(&testPageBuilder{}, &pagebuild.Store{Directory: t.TempDir()})
	pagesCreate(t, h, ws, user, "health")
	mustExec(t, h.db, `INSERT INTO page_project_builds
		(id, page_id, source_revision, source_digest, state, created_at)
		SELECT 'pending', id, 1, ?, 'running', datetime('now') FROM pages WHERE workspace_id=? AND slug='health'`,
		strings.Repeat("a", 64), ws)
	mustExec(t, h.db, `CREATE TRIGGER blocked_recovery BEFORE UPDATE ON page_project_builds
		BEGIN SELECT RAISE(FAIL, 'blocked recovery'); END`)

	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.builds.resultCtx = lifetime
	router := &Router{stopBuildResults: cancel}
	if !waitForBackgroundWork(time.Second) {
		t.Fatal("unexpected work before recovery")
	}
	if err := h.recoverPageBuilds(t.Context()); err != nil {
		t.Fatal(err)
	}
	if waitForBackgroundWork(20 * time.Millisecond) {
		t.Fatal("pending recovery retry was not registered")
	}
	start := time.Now()
	router.Shutdown()
	if lifetime.Err() == nil || !waitForBackgroundWork(time.Second) || time.Since(start) > 2*time.Second {
		t.Fatal("shutdown did not cancel and drain recovery before the retry timer")
	}
}
