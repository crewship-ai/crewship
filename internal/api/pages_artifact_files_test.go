package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/diskusage"
)

const artifactFilesURL = "/api/v1/pages/matrix/artifact/files"

var (
	filesPNG = "\x89PNG\r\n\x1a\n" + strings.Repeat("p", 600)
	filesPDF = "%PDF-1.7\n" + strings.Repeat("d", 40)
)

// artifactSourceStub stands in for crewshipd's download funnel.
type artifactSourceStub struct {
	mu     sync.Mutex
	files  map[string]string // crew + ":" + file
	opened []string
	during func()
}

func (f *artifactSourceStub) open(_ context.Context, crew, file string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.opened = append(f.opened, crew+":"+file)
	f.mu.Unlock()
	if f.during != nil {
		f.during()
	}
	body, ok := f.files[crew+":"+file]
	if !ok {
		return nil, artifactSourceMissing("")
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

func plentyOfDisk(t *testing.T) {
	t.Helper()
	old := artifactFilesDiskUsage
	artifactFilesDiskUsage = func(string) (diskusage.Stats, error) {
		return diskusage.Stats{FreeBytes: 1 << 40}, nil
	}
	t.Cleanup(func() { artifactFilesDiskUsage = old })
}

// filesMatrix is the shared RBAC Project (pin 2, latest 3) with a crew that
// author and editor belong to.
func filesMatrix(t *testing.T) (*rbacMatrix, *artifactSourceStub) {
	t.Helper()
	m := guestArtifactMatrix(t)
	plentyOfDisk(t)
	mustExec(t, m.f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('fcrew',?,'Files','files')`, rbacWS)
	mustExec(t, m.f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('foreign','ws-new','Foreign','foreign')`)
	for _, u := range []string{"author", "editor"} {
		mustExec(t, m.f.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES(?,'fcrew',?,'MEMBER')`, "cm-"+u, u)
	}
	src := &artifactSourceStub{files: map[string]string{
		"fcrew:shared/a.jpg": filesPNG + "j", "fcrew:shared/a.png": filesPNG, "fcrew:shared/b.png": filesPNG + "b", "fcrew:shared/plan.pdf": filesPDF,
		"fcrew:shared/page.html": "<script>1</script>", "foreign:shared/a.png": filesPNG,
	}}
	m.f.r.pages.crewFiles, m.f.r.pages.storagePath = src.open, t.TempDir()
	return m, src
}

func filesAddBody(base int, crew string, pairs ...string) string {
	add := []map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		add = append(add, map[string]any{"path": pairs[i], "source": map[string]any{"crew_id": crew, "path": pairs[i+1]}})
	}
	raw, _ := json.Marshal(map[string]any{"base_version": base, "add": add})
	return string(raw)
}

func filesOf(t *testing.T, rr *httptest.ResponseRecorder) (out artifactFilesResponse) {
	t.Helper()
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		t.Fatalf("list files: %d %.300s", rr.Code, rr.Body)
	}
	return out
}

func wantRefusal(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var body map[string]any
	if json.Unmarshal(rr.Body.Bytes(), &body) != nil || rr.Code != status || body["code"] != code {
		t.Fatalf("got %d %.300s, want %d %s", rr.Code, rr.Body, status, code)
	}
	return body
}

func TestArtifactFilesAddListAndServe(t *testing.T) {
	m, _ := filesMatrix(t)
	body := filesAddBody(3, "fcrew", "photos/a.png", "shared/a.png", "photos/fake.jpg", "shared/a.jpg", "docs/plan.pdf", "shared/plan.pdf", "docs/page.html", "shared/page.html")
	rr := m.do("author", "POST", artifactFilesURL, body)
	var receipt artifactFilesReceipt
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &receipt) != nil || receipt.Version != 4 || receipt.Added != 4 || receipt.Replayed {
		t.Fatalf("add: %d %s", rr.Code, rr.Body)
	}
	// The same request after a lost response makes no second version.
	if rr = m.do("author", "POST", artifactFilesURL, body); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &receipt) != nil || receipt.Version != 4 || !receipt.Replayed {
		t.Fatalf("replay: %d %s", rr.Code, rr.Body)
	}
	owner := filesOf(t, m.do("author", "GET", artifactFilesURL, ""))
	if owner.Version != 4 || len(owner.Files) != 4 {
		t.Fatalf("owner list %+v", owner)
	}
	sha := map[string]string{}
	for _, f := range owner.Files {
		sha[f.Path] = f.SHA256
		if f.Source == nil || f.Source.CrewID != "fcrew" || !strings.HasPrefix(f.Source.Path, "shared/") {
			t.Errorf("owner does not see where %s came from: %+v", f.Path, f.Source)
		}
		// A PNG named .jpg and any HTML are downloads, never displayed.
		if want := f.Path == "photos/a.png" || f.Path == "docs/plan.pdf"; f.Inline != want {
			t.Errorf("%s inline=%v type=%s", f.Path, f.Inline, f.MediaType)
		}
	}
	rr = m.do("author", "GET", artifactFilesURL+"/"+sha["photos/a.png"], "")
	h := rr.Header()
	if rr.Code != 200 || rr.Body.String() != filesPNG || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "inline") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("ETag") != `"`+sha["photos/a.png"]+`"` {
		t.Fatalf("image: %d %v", rr.Code, h)
	}
	rr = m.do("author", "GET", artifactFilesURL+"/"+sha["docs/page.html"], "")
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("html was not a download: %d %v", rr.Code, rr.Header())
	}
	// Publishing sources keeps the files; removing one is a new version.
	wantCode(t, m.do("author", "POST", "/api/v1/pages/matrix/artifact/versions", rbacProjectBody(4, 5)), 200, "publish sources")
	wantCode(t, m.do("author", "POST", artifactFilesURL, `{"base_version":5,"remove":["photos/a.png"]}`), 200, "remove")
	diff := filesOf(t, m.do("author", "GET", artifactFilesURL+"?since=4", ""))
	if diff.Version != 6 || len(diff.Files) != 3 || diff.Diff == nil || fmt.Sprint(diff.Diff.Removed) != "[photos/a.png]" {
		t.Fatalf("diff %+v", diff)
	}
	wantCode(t, m.do("author", "GET", artifactFilesURL+"/"+sha["photos/a.png"], ""), 404, "removed file in latest")
	wantCode(t, m.do("author", "GET", artifactFilesURL+"/"+sha["photos/a.png"]+"?version=5", ""), 200, "removed file in its version")
	wantCode(t, m.do("author", "POST", artifactFilesURL, `{"base_version":3,"remove":["docs/plan.pdf"]}`), 409, "stale base")
	for _, bad := range []string{`{"base_version":6}`, `{"remove":["x"]}`, `{"base_version":6,"remove":["x"],"extra":1}`} {
		wantCode(t, m.do("author", "POST", artifactFilesURL, bad), 400, bad)
	}
}

// Readers hold the pin and nothing else: not the files of a newer version, not
// where a file came from, and nothing after their access is revoked.
func TestArtifactFilesFollowTheVersionTheReaderMaySee(t *testing.T) {
	m, _ := filesMatrix(t)
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")), 200, "v4")
	wantCode(t, m.do("author", "POST", "/api/v1/pages/matrix/artifact/share", `{"base_version":4,"version":4}`), 200, "share v4")
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "b.png", "shared/b.png")), 200, "v5")
	sha := map[string]string{}
	for _, f := range filesOf(t, m.do("author", "GET", artifactFilesURL, "")).Files {
		sha[f.Path] = f.SHA256
	}
	for _, reader := range []string{"guest", "reader", "commenter"} {
		rr := m.do(reader, "GET", artifactFilesURL, "")
		if got := filesOf(t, rr); got.Version != 4 || len(got.Files) != 1 || got.Files[0].Path != "a.png" {
			t.Fatalf("%s sees %+v", reader, got)
		}
		for _, path := range []string{"", "/artifact"} {
			url := artifactFilesURL
			if path != "" {
				url = "/api/v1/pages/matrix/artifact"
			}
			if body := m.do(reader, "GET", url, "").Body.String(); strings.Contains(body, "fcrew") || strings.Contains(body, "shared/a.png") {
				t.Errorf("%s learned the source: %s", reader, body)
			}
		}
		wantCode(t, m.do(reader, "GET", artifactFilesURL+"/"+sha["a.png"], ""), 200, reader+" pinned file")
		wantCode(t, m.do(reader, "GET", artifactFilesURL+"/"+sha["a.png"]+"?version=4", ""), 200, reader+" pinned file by version")
		for _, path := range []string{"/" + sha["b.png"], "/" + sha["b.png"] + "?version=5", "/" + sha["a.png"] + "?version=5", "?version=5", "?version=3", "?since=3", "/" + strings.Repeat("0", 64)} {
			wantCode(t, m.do(reader, "GET", artifactFilesURL+path, ""), 404, reader+" outside the pin "+path)
		}
		if rr := m.do(reader, "POST", artifactFilesURL, `{"base_version":5,"remove":["a.png"]}`); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s changed files: %d", reader, rr.Code)
		}
	}
	// An editor reads the latest without its provenance.
	rr := m.do("editor", "GET", artifactFilesURL, "")
	if got := filesOf(t, rr); got.Version != 5 || len(got.Files) != 2 || strings.Contains(rr.Body.String(), "fcrew") {
		t.Fatalf("editor sees %s", rr.Body)
	}
	// By number also the shared version and its files, and nothing older.
	rr = m.do("editor", "GET", artifactFilesURL+"?version=4", "")
	if got := filesOf(t, rr); got.Version != 4 || len(got.Files) != 1 || strings.Contains(rr.Body.String(), "fcrew") {
		t.Fatalf("editor sees in the shared version %s", rr.Body)
	}
	wantCode(t, m.do("editor", "GET", artifactFilesURL+"/"+sha["a.png"]+"?version=4", ""), 200, "editor shared file")
	for _, path := range []string{"/" + sha["b.png"] + "?version=4", "?version=3", "?version=4&since=3"} {
		wantCode(t, m.do("editor", "GET", artifactFilesURL+path, ""), 404, "editor outside latest and shared "+path)
	}
	// An administrator reads it with provenance and leaves an audit record.
	before := m.audits("wsadmin")
	if rr = m.do("wsadmin", "GET", artifactFilesURL+"/"+sha["b.png"], ""); rr.Code != 200 || m.audits("wsadmin") != before+1 {
		t.Fatalf("administrator read: %d, audits %d→%d", rr.Code, before, m.audits("wsadmin"))
	}
	wantCode(t, m.do("bystander", "GET", artifactFilesURL, ""), 404, "unshared guest")

	mustExec(t, m.f.db, `DELETE FROM page_grants WHERE page_id=? AND subject_id IN ('guest','reader')`, m.page)
	for _, reader := range []string{"guest", "reader"} {
		for _, path := range []string{"", "/" + sha["a.png"], "/" + sha["a.png"] + "?version=4"} {
			if rr := m.do(reader, "GET", artifactFilesURL+path, ""); rr.Code != 404 && rr.Code != 403 {
				t.Errorf("revoked %s still reads %q: %d", reader, path, rr.Code)
			}
		}
	}
	// A cached copy is revalidated against current access.
	req := httptest.NewRequest("GET", artifactFilesURL+"/"+sha["a.png"]+rbacQ, nil)
	req.Header.Set("Authorization", "Bearer "+m.tokens["reader"])
	req.Header.Set("If-None-Match", `"`+sha["a.png"]+`"`)
	rec := httptest.NewRecorder()
	m.f.r.ServeHTTP(rec, req)
	if rec.Code == 304 || rec.Code == 200 {
		t.Fatalf("revoked reader revalidated a cached copy: %d", rec.Code)
	}
}

// Write on the artifact is not read on the source, and the other way round.
func TestArtifactFilesNeedBothRights(t *testing.T) {
	m, src := filesMatrix(t)
	try := func(user, crew, path string) *httptest.ResponseRecorder {
		return m.do(user, "POST", artifactFilesURL, filesAddBody(3, crew, "x.png", path))
	}
	mustExec(t, m.f.db, `DELETE FROM crew_members WHERE user_id='editor'`)
	for _, c := range []struct {
		name, user, crew, path, code string
		status                       int
	}{
		{"editor without the crew", "editor", "fcrew", "shared/a.png", "source_not_found", 404},
		{"crew of another workspace", "author", "foreign", "shared/a.png", "source_not_found", 404},
		{"missing crew", "author", "nowhere", "shared/a.png", "source_not_found", 404},
		{"memory", "author", "fcrew", "shared/.memory/a.png", "", 0},
		{"trash", "author", "fcrew", "shared/.trash/a.png", "", 0},
		{"chat attachment", "author", "fcrew", "fcrew/bot/attachments/chat/a/x.png", "", 0},
		{"traversal", "author", "fcrew", "shared/../../other/a.png", "", 0},
	} {
		rr := try(c.user, c.crew, c.path)
		if c.code != "" {
			wantRefusal(t, rr, c.status, c.code)
		} else if rr.Code != 403 && rr.Code != 404 && rr.Code != 400 {
			t.Errorf("%s: %d %s", c.name, rr.Code, rr.Body)
		}
	}
	if len(src.opened) != 0 {
		t.Fatalf("a refused source was opened: %v", src.opened)
	}
	// A caller without write learns nothing about the source.
	if rr := m.do("reader", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "x.png", "shared/a.png")); strings.Contains(rr.Body.String(), "source_") || rr.Code == 200 {
		t.Fatalf("reader: %d %s", rr.Code, rr.Body)
	}
	wantRefusal(t, try("author", "fcrew", "shared/none.png"), 404, "source_not_found")

	// Access to the source lost while it is copied.
	src.during = func() { mustExec(t, m.f.db, `DELETE FROM crew_members WHERE user_id='author'`) }
	wantRefusal(t, try("author", "fcrew", "shared/a.png"), 404, "source_not_found")
	src.during = nil
	if got := filesOf(t, m.do("author", "GET", artifactFilesURL, "")); got.Version != 3 || len(got.Files) != 0 {
		t.Fatalf("a refused change was saved: %+v", got)
	}
}

type brokenBody struct{ sent bool }

func (b *brokenBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, io.ErrUnexpectedEOF
	}
	b.sent = true
	return copy(p, filesPNG), nil
}
func (*brokenBody) Close() error { return nil }

func TestArtifactFilesRefusalsSayWhatToDo(t *testing.T) {
	m, src := filesMatrix(t)
	add := filesAddBody(3, "fcrew", "a.png", "shared/a.png")

	changed := strings.Replace(add, `"path":"shared/a.png"`, `"path":"shared/a.png","sha256":"`+strings.Repeat("0", 64)+`"`, 1)
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, changed), 409, "source_changed")

	m.f.r.pages.crewFiles = func(context.Context, string, string) (io.ReadCloser, error) { return &brokenBody{}, nil }
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, add), 409, "source_unavailable")
	m.f.r.pages.crewFiles = src.open

	artifactFilesDiskUsage = func(string) (diskusage.Stats, error) { return diskusage.Stats{FreeBytes: 1 << 20}, nil }
	body := wantRefusal(t, m.do("author", "POST", artifactFilesURL, add), 507, "artifact_files_disk")
	if body["required_free_bytes"].(float64) < 1<<30 || !strings.Contains(body["error"].(string), "Nothing was saved") {
		t.Fatalf("disk refusal %v", body)
	}
	plentyOfDisk(t)

	m.f.r.pages.crewFiles = func(context.Context, string, string) (io.ReadCloser, error) {
		return io.NopCloser(io.LimitReader(zeroSource{}, artifacts.MaxAttachedFileBytes+1)), nil
	}
	body = wantRefusal(t, m.do("author", "POST", artifactFilesURL, add), 413, "artifact_files_limit")
	if body["limit"] != "file_bytes" || body["allowed"].(float64) != float64(artifacts.MaxAttachedFileBytes) {
		t.Fatalf("file limit %v", body)
	}
	m.f.r.pages.crewFiles = nil
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, add), 503, "artifact_files_unavailable")
}

type zeroSource struct{}

func (zeroSource) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// How much hidden history holds is the owner's to know.
func TestArtifactFilesHistoryLimitNamesUsageToTheOwnerOnly(t *testing.T) {
	err := fmt.Errorf("save: %w", &artifacts.AttachedFileLimitError{Limit: artifacts.LimitHistoryBytes, Used: 900 << 20, Needed: 1100 << 20, Allowed: 1 << 30})
	for _, owner := range []bool{true, false} {
		w := httptest.NewRecorder()
		if !artifactFilesRefusal(w, err, owner) {
			t.Fatal("not handled")
		}
		body := wantRefusal(t, w, 413, "artifact_files_limit")
		text := body["error"].(string)
		if _, used := body["used"]; used != owner || strings.Contains(text, "900.0 MiB") != owner {
			t.Errorf("owner=%v body %v", owner, body)
		}
		if !strings.Contains(text, "1024.0 MiB") || !strings.Contains(text, "new artifact") {
			t.Errorf("no way forward: %s", text)
		}
	}
	if artifactFilesRefusal(httptest.NewRecorder(), errors.New("other"), true) {
		t.Fatal("claimed an unrelated error")
	}
}

func artifactFilesRig(t *testing.T) (*runScopeRig, *artifactSourceStub, string) {
	t.Helper()
	g := newRunScopeRig(t, func(f *artifactPrincipalFixture) {
		// The person the run works for may read the crew's files.
		mustExec(t, f.rig.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('files-member',?,?,'MEMBER')`, f.a.CrewID, f.a.HumanUserID)
	})
	plentyOfDisk(t)
	crew := g.f.a.CrewID
	src := &artifactSourceStub{files: map[string]string{
		crew + ":shared/a.png": filesPNG, crew + ":" + crew + "/principal-agent/b.png": filesPNG + "b",
	}}
	g.router.pages.crewFiles, g.router.pages.storagePath = src.open, t.TempDir()
	return g, src, crew
}

func sourceUser(t *testing.T, g *runScopeRig, page, path string) string {
	t.Helper()
	var user string
	if err := g.f.rig.db.QueryRow(`SELECT coalesce(source_user_id,'') FROM artifact_version_files WHERE page_id=? AND path=? ORDER BY version DESC LIMIT 1`, page, path).Scan(&user); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestArtifactFilesAgentReachesOnlyItsOwnFolders(t *testing.T) {
	g, src, crew := artifactFilesRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "agent-files")
	g.madeHere(t, id)
	g.create(t, g.f.a.HumanUserID, "MEMBER", "agent-other")
	g.start(t, id)
	for _, source := range []string{
		"/output/other-agent/a.png", "/output/a.png", "/output/principal-agent-2/a.png", "/crew/agents/other/a.png", "/crew/shared/../secret.png",
		"/output/principal-agent/../other-agent/a.png", "/secrets/key.pem", "/etc/passwd", "/workspace/a.png", "shared/a.png", crew + "/principal-agent/b.png",
		"/crew/shared/.memory/a.png", "/crew/shared/.trash/a.png", "/output/principal-agent/.memory/a.png",
	} {
		w := g.tool("artifact_files_add", "agent-files", fmt.Sprintf(`{"base_version":1,"add":[{"path":"x.png","source":%q}]}`, source))
		if w.Code != 403 && w.Code != 404 {
			t.Errorf("agent source %s: %d %s", source, w.Code, w.Body)
		}
	}
	if len(src.opened) != 0 {
		t.Fatalf("a refused source was opened: %v", src.opened)
	}
	add := `{"base_version":1,"add":[{"path":"photos/a.png","source":"/crew/shared/a.png"},{"path":"photos/b.png","source":"/output/principal-agent/b.png"}]}`
	for i, replayed := range []bool{false, true} {
		w := g.tool("artifact_files_add", "agent-files", add)
		var receipt artifactFilesReceipt
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Version != 2 || receipt.Replayed != replayed {
			t.Fatalf("add %d: %d %s", i, w.Code, w.Body)
		}
	}
	if got := sourceUser(t, g, id, "photos/a.png"); got != g.f.a.HumanUserID {
		t.Fatalf("import recorded %q, want the run's human", got)
	}
	// The run reads as its human but never learns where files came from.
	list := g.tool("artifact_files_list", "agent-files", `{}`)
	if list.Code != 200 || !strings.Contains(list.Body.String(), "photos/b.png") || strings.Contains(list.Body.String(), `"source"`) {
		t.Fatalf("list: %d %s", list.Code, list.Body)
	}
	if w := g.tool("artifact_files_remove", "agent-files", `{"base_version":2,"remove":["photos/a.png"]}`); w.Code != 200 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	for _, c := range []struct{ operation, payload string }{
		{"artifact_files_add", strings.Replace(add, `"base_version":1`, `"base_version":1,"crew_id":"x"`, 1)},
		{"artifact_files_add", `{"base_version":3,"remove":["photos/b.png"]}`},
		{"artifact_files_remove", strings.Replace(add, "1", "3", 1)},
	} {
		wantCode(t, g.tool(c.operation, "agent-files", c.payload), 400, c.operation+c.payload)
	}
	// An artifact outside the run's scope.
	if w := g.tool("artifact_files_add", "agent-other", add); w.Code == 200 {
		t.Fatal("run changed an artifact it was not given")
	}
	if w := g.tool("artifact_files_list", "agent-other", `{}`); w.Code == 200 {
		t.Fatal("run listed an artifact it was not given")
	}
}

func TestArtifactFilesUnattendedRun(t *testing.T) {
	g, src, _ := artifactFilesRig(t)
	id := g.standing(t, "unattended-files", g.f.a.AgentID, "write", g.f.a.HumanUserID)
	g.madeHere(t, id)
	g.start(t, id)
	add := `{"base_version":%d,"add":[{"path":"a.png","source":"/crew/shared/a.png"},{"path":"b.png","source":"/crew/shared/a.png"}]}`
	if w := g.tool("artifact_files_add", "unattended-files", fmt.Sprintf(add, 1)); w.Code != 200 {
		t.Fatalf("add for a person: %d %s", w.Code, w.Body)
	}
	src.opened = nil
	run := g.unattended(t, "files-run", g.f.a.AgentID, "SCHEDULED")
	// Even the owner's write grant does not stand in for a person's right to
	// the source.
	for _, payload := range []string{fmt.Sprintf(add, 2), `{"base_version":2,"add":[{"path":"c.png","source":"/crew/shared/a.png"}],"remove":["a.png"]}`} {
		body := wantRefusal(t, run.tool(g, "artifact_files_add", "unattended-files", payload), 403, "person_required")
		if text, _ := body["error"].(string); !strings.Contains(text, "Ask a person") {
			t.Errorf("the refusal does not say what to do: %q", text)
		}
	}
	if len(src.opened) != 0 {
		t.Fatalf("a refused source was opened: %v", src.opened)
	}
	w := run.tool(g, "artifact_files_list", "unattended-files", `{}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"version":2`) || strings.Contains(w.Body.String(), `"source"`) {
		t.Fatalf("unattended list: %d %s", w.Code, w.Body)
	}
	if w = run.tool(g, "artifact_files_remove", "unattended-files", `{"base_version":2,"remove":["a.png"]}`); w.Code != 200 {
		t.Fatalf("unattended remove: %d %s", w.Code, w.Body)
	}
	mustExec(t, g.f.rig.db, `DELETE FROM page_grants WHERE page_id=?`, id)
	if w = run.tool(g, "artifact_files_remove", "unattended-files", `{"base_version":3,"remove":["b.png"]}`); w.Code == 200 {
		t.Fatal("revoked grant still changed files")
	}
}

func TestArtifactFileMediaTypeIsTheServersOwn(t *testing.T) {
	for _, c := range []struct{ name, head, want string }{
		{"a.png", filesPNG, "image/png"}, {"a.PNG", filesPNG, "image/png"}, {"a.jpg", filesPNG, "application/octet-stream"},
		{"a.pdf", filesPDF, "application/pdf"}, {"a.pdf", "<html>", "application/octet-stream"}, {"a.exe", "MZ", "application/octet-stream"},
	} {
		if got := artifactFileMediaType(c.name, []byte(c.head)); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if artifactFileInlineTypes[artifactFileMediaType("a.svg", bytes.Repeat([]byte("<svg/>"), 2))] {
		t.Error("SVG would be displayed")
	}
}

// The import asks for a plain read, and a refused link reaches both a person
// and an agent as one clear sentence with nothing saved.
func TestArtifactFilesRefuseLinks(t *testing.T) {
	var queries []string
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Get("plain"))
		http.Error(w, "links are not served", http.StatusUnprocessableEntity)
	}))
	check := func(rr *httptest.ResponseRecorder) {
		t.Helper()
		if body := wantRefusal(t, rr, 403, "source_link"); body["error"] != "Links can't be added. Copy the file itself." {
			t.Errorf("message %q", body["error"])
		}
	}
	m, _ := filesMatrix(t)
	m.f.r.pages.crewFiles = NewProxyHandler(m.f.db, newTestLogger(), sock).openCrewFile
	check(m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")))
	if got := filesOf(t, m.do("author", "GET", artifactFilesURL, "")); got.Version != 3 {
		t.Fatalf("a refused link was saved: %+v", got)
	}

	g, _, _ := artifactFilesRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "agent-links")
	g.madeHere(t, id)
	g.start(t, id)
	g.router.pages.crewFiles = NewProxyHandler(g.f.rig.db, newTestLogger(), sock).openCrewFile
	check(g.tool("artifact_files_add", "agent-links", `{"base_version":1,"add":[{"path":"a.png","source":"/output/principal-agent/a.png"}]}`))
	if fmt.Sprint(queries) != "[1 1]" {
		t.Fatalf("plain reads asked for: %v", queries)
	}
}

// An attached file may be larger than an issue attachment, so its content must
// not go through the reader that stops at that smaller limit.
func TestArtifactFileContentHasNoReadLimit(t *testing.T) {
	root, body := t.TempDir(), "longer than the limit"
	sha := attachmentDigest([]byte(body))
	name, err := attachmentBlobPath(root, "ws", sha)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readAttachmentBlobUpTo(root, "ws", sha, 4); err != nil || string(got) == body {
		t.Fatalf("the limited reader returned everything: %q %v", got, err)
	}
	f, err := openArtifactFileBlob(root, "ws", artifacts.AttachedFile{SHA256: sha, Size: int64(len(body))})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); err != nil || string(got) != body {
		t.Fatalf("content %q %v", got, err)
	}
}

// A restore can bring a version whose file the backup did not hold. The rest
// of the version stays readable and the file says what to do.
func TestArtifactFileMissingFromStorageIsExplained(t *testing.T) {
	m, _ := filesMatrix(t)
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")), 200, "add")
	list := filesOf(t, m.do("author", "GET", artifactFilesURL, ""))
	if len(list.Files) != 1 {
		t.Fatalf("files %+v", list.Files)
	}
	sha := list.Files[0].SHA256
	name, err := attachmentBlobPath(m.f.r.pages.storagePath, rbacWS, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(name); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, m.do("author", "GET", artifactFilesURL+"/"+sha, ""), 404, "artifact_file_missing")
	if got := filesOf(t, m.do("author", "GET", artifactFilesURL, "")); len(got.Files) != 1 {
		t.Fatalf("the list lost the file: %+v", got)
	}
	if err = os.WriteFile(name, []byte("cut"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, m.do("author", "GET", artifactFilesURL+"/"+sha, ""), 500, "artifact_file_damaged")
}
