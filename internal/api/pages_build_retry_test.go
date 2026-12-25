package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pagebuild"
	"github.com/crewship-ai/crewship/internal/pages"
)

func TestPageBuildRetryReturnsOriginalJob(t *testing.T) {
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
	store := &pagebuild.Store{Directory: t.TempDir()}
	h.SetBuildWorker(worker, store)
	pagesCreate(t, h, ws, user, "health")
	if w := projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	send := func(key, actor string, revision int, want int) pageBuildRecord {
		t.Helper()
		r := pagesRequest(t, "POST", "/", ws, actor, "OWNER", fmt.Sprintf(`{"expected_revision":%d}`, revision))
		r.SetPathValue("slug", "health")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		h.BuildProject(w, r)
		if w.Code != want {
			t.Fatalf("build returned %d, want %d: %s", w.Code, want, w.Body.String())
		}
		var job pageBuildRecord
		if want == 202 && (json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "") {
			t.Fatal("missing job receipt")
		}
		return job
	}
	send("bad key", user, 1, 400)
	first := send("attempt", user, 1, 202)
	if got := send("attempt", user, 1, 202); got.ID != first.ID || got.State != "running" {
		t.Fatal("retry lost the running job")
	}
	send("attempt", user, 2, 409)
	send("other", user, 1, 429)
	// A second caller cannot recover this receipt with a guessed key.
	r := pagesRequest(t, "POST", "/", ws, "other", "MEMBER", `{"expected_revision":1}`)
	r.SetPathValue("slug", "health")
	r.Header.Set("Idempotency-Key", "attempt")
	w := httptest.NewRecorder()
	h.BuildProject(w, r)
	if w.Code != 404 {
		t.Fatalf("unauthorized replay: %d", w.Code)
	}
	if pageBuildRequestID(r, "health", "attempt") == pageBuildRequestID(pagesRequest(t, "POST", "/", ws, user, "OWNER", ""), "health", "attempt") {
		t.Fatal("request key is not caller-scoped")
	}
	close(worker.release)
	wait := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for len(h.builds.slot) != 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(h.builds.slot) != 0 {
			t.Fatal("worker never finished")
		}
	}
	wait()
	h.SetBuildWorker(worker, store)
	if got := send("attempt", user, 1, 202); got.ID != first.ID || got.State != "ready" || worker.calls.Load() != 1 {
		t.Fatal("completed job replay failed")
	}
	if got := send("intentional", user, 1, 202); got.ID == first.ID {
		t.Fatal("new build reused a job")
	}
	wait()
	if worker.calls.Load() != 2 {
		t.Fatal("unexpected build count")
	}
	if w := projectPut(t, h, ws, user, "OWNER", "health", 1, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if got := send("attempt", user, 1, 202); got.ID != first.ID {
		t.Fatal("edit hid accepted job")
	}
	send("attempt", user, 2, 409)
}

func TestPageBuildRetryConcurrentEditorsAndRevocation(t *testing.T) {
	h, _, _, ws, owner := newPagesFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	worker := &testPageBuilder{}
	h.SetBuildWorker(worker, &pagebuild.Store{Directory: t.TempDir()})
	pagesCreate(t, h, ws, owner, "health")
	if w := projectPut(t, h, ws, owner, "OWNER", "health", 0, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	for _, actor := range []string{"editor-one", "editor-two"} {
		pagesSeedUser(t, h, ws, actor, actor+"@example.org", "MEMBER")
		if _, err := h.db.Exec("INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) SELECT id,'user',?,'write',? FROM pages WHERE slug='health'", actor, owner); err != nil {
			t.Fatal(err)
		}
	}
	request := func(actor string, rev int) *http.Request {
		r := pagesRequest(t, "POST", "/", ws, actor, "MEMBER", fmt.Sprintf(`{"expected_revision":%d}`, rev))
		r.SetPathValue("slug", "health")
		r.Header.Set("Idempotency-Key", "same-key")
		return r
	}
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		r := request("editor-one", 1)
		go func() {
			<-start
			w := httptest.NewRecorder()
			h.BuildProject(w, r)
			responses <- w
		}()
	}
	close(start)
	receipt := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var job pageBuildRecord
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
			t.Fatalf("build %d %s", w.Code, w.Body.String())
		}
		return job.ID
	}
	a, b := <-responses, <-responses
	id := receipt(a)
	if receipt(b) != id {
		t.Fatal("concurrent retry started a new build")
	}
	wait := func() {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for len(h.builds.slot) != 0 && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if len(h.builds.slot) != 0 {
			t.Fatal("build slot still held")
		}
	}
	wait()
	if worker.calls.Load() != 1 {
		t.Fatal("concurrent worker duplication")
	}
	second := httptest.NewRecorder()
	h.BuildProject(second, request("editor-two", 1))
	if receipt(second) == id {
		t.Fatal("second editor got first editor's receipt")
	}
	wait()
	if _, err := h.db.Exec("UPDATE page_grants SET level='read' WHERE subject_id='editor-one'"); err != nil {
		t.Fatal(err)
	}
	if w := pagesGetStatus(t, h, ws, "editor-one", "MEMBER", "health"); w.Code != 200 {
		t.Fatalf("former editor lost Read: %d", w.Code)
	}
	for _, rev := range []int{1, 2} {
		w := httptest.NewRecorder()
		h.BuildProject(w, request("editor-one", rev))
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), id) {
			t.Fatalf("revoked editor got %d for revision %d", w.Code, rev)
		}
	}
	if worker.calls.Load() != 2 {
		t.Fatal("unexpected build after revocation")
	}
}
