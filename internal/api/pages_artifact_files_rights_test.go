package api

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const agentSourceRefusal = "You don't have access to this file. Ask a crew manager."

func wantFiles(t *testing.T, m *rbacMatrix, version int64, count int) artifactFilesResponse {
	t.Helper()
	got := filesOf(t, m.do("author", "GET", artifactFilesURL, ""))
	if got.Version != version || len(got.Files) != count {
		t.Fatalf("version %d with %d files, want %d with %d", got.Version, len(got.Files), version, count)
	}
	return got
}

// An administrator reads every crew. One who stops being an administrator
// while the files are copied saves nothing.
func TestArtifactFilesUseTheCurrentRoleAfterCopying(t *testing.T) {
	m, src := filesMatrix(t)
	mustExec(t, m.f.db, `DELETE FROM crew_members WHERE user_id='author'`)
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id='author'`)
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")), 200, "administrator adds")
	src.during = func() { mustExec(t, m.f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='author'`) }
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "b.png", "shared/b.png")), 404, "source_not_found")
	wantFiles(t, m, 4, 1)
}

// A grant to one file or folder is all its holder can attach from.
func TestArtifactFilesFromAGrantAlone(t *testing.T) {
	m, src := filesMatrix(t)
	src.files["fcrew:shared/trip/in.png"], src.files["fcrew:shared/tripod.png"] = filesPNG, filesPNG
	mustExec(t, m.f.db, `DELETE FROM crew_members WHERE user_id='author'`)
	for i, key := range []string{"crews/fcrew/shared/trip", "crews/fcrew/shared/a.png"} {
		mustExec(t, m.f.db, `INSERT INTO crew_file_grants(id,workspace_id,crew_id,user_id,storage_key,level) VALUES(?,?,'fcrew','author',?,'viewer')`, fmt.Sprint("fg", i), rbacWS, key)
	}
	for _, beside := range []string{"shared/b.png", "shared/tripod.png", "shared/a.png.bak", "fcrew/bot/x.png"} {
		wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "x.png", beside)), 404, "source_not_found")
	}
	if len(src.opened) != 0 {
		t.Fatalf("a file beside the grant was opened: %v", src.opened)
	}
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "in.png", "shared/trip/in.png", "a.png", "shared/a.png")), 200, "granted files")
	// One refused file refuses the whole change.
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "c.png", "shared/a.png", "d.png", "shared/b.png")), 404, "source_not_found")
	src.during = func() { mustExec(t, m.f.db, `DELETE FROM crew_file_grants WHERE user_id='author'`) }
	wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "e.png", "shared/a.png")), 404, "source_not_found")
	wantFiles(t, m, 4, 2)
}

func TestArtifactFilesHistoryLimitOverHTTP(t *testing.T) {
	m, _ := filesMatrix(t)
	mustExec(t, m.f.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,?)`, rbacWS, m.page, strings.Repeat("9", 64), 1<<30-10)
	for user, owner := range map[string]bool{"author": true, "editor": false} {
		body := wantRefusal(t, m.do(user, "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")), 413, "artifact_files_limit")
		if _, used := body["used"]; body["limit"] != "history_bytes" || used != owner {
			t.Errorf("%s: %v", user, body)
		}
	}
	wantFiles(t, m, 3, 0)
}

// A path that cannot be used is refused before a single file is opened.
func TestArtifactFilesCheckTargetsBeforeCopying(t *testing.T) {
	m, src := filesMatrix(t)
	for _, paths := range [][]string{{"../a.png"}, {"/a.png"}, {"photos//a.png"}, {"a.png", "a.png"}, {"index.html"}, {"index.html/a.png"}, {"a", "a/b.png"}} {
		var pairs []string
		for _, p := range paths {
			pairs = append(pairs, p, "shared/a.png")
		}
		wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", pairs...)), 400, fmt.Sprint(paths))
	}
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(1, "fcrew", "a.png", "shared/a.png")), 409, "stale base")
	if len(src.opened) != 0 {
		t.Fatalf("copied before the check: %v", src.opened)
	}
}

// A source that never ends its answer gives up its place in the queue, and
// what was already copied is removed.
func TestArtifactFilesImportHasOneTimeLimit(t *testing.T) {
	m, src := filesMatrix(t)
	previous := artifactFilesImportTimeout
	t.Cleanup(func() { artifactFilesImportTimeout = previous })
	artifactFilesImportTimeout = 50 * time.Millisecond
	m.f.r.pages.crewFiles = func(ctx context.Context, crew, file string) (io.ReadCloser, error) {
		if file == "shared/a.png" {
			return src.open(ctx, crew, file)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	add := filesAddBody(3, "fcrew", "a.png", "shared/a.png", "b.png", "shared/b.png")
	// More times than there are places.
	for range cap(artifactFilesImportSlots) + 1 {
		wantRefusal(t, m.do("author", "POST", artifactFilesURL, add), 504, "artifact_files_timeout")
	}
	wantNothingStored(t, m)
	artifactFilesImportTimeout, m.f.r.pages.crewFiles = previous, src.open
	wantCode(t, m.do("author", "POST", artifactFilesURL, add), 200, "after the slow source")
}

func wantNothingStored(t *testing.T, m *rbacMatrix) {
	t.Helper()
	_ = filepath.WalkDir(m.f.r.pages.storagePath, func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			t.Errorf("left behind: %s %v", name, err)
		}
		return nil
	})
	wantFiles(t, m, 3, 0)
}

// Imports queue among themselves: they neither wait for uploads nor hold them
// up, and waiting counts into the time limit.
func TestArtifactFilesImportsHaveTheirOwnPlaces(t *testing.T) {
	m, src := filesMatrix(t)
	fill := func(slots chan struct{}) (empty func()) {
		for range cap(slots) {
			slots <- struct{}{}
		}
		return func() {
			for range cap(slots) {
				<-slots
			}
		}
	}
	empty := fill(artifactUploadSlots)
	rr := m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png"))
	empty()
	wantCode(t, rr, 200, "import while uploads are full")

	previous := artifactFilesImportTimeout
	t.Cleanup(func() { artifactFilesImportTimeout = previous })
	artifactFilesImportTimeout = 50 * time.Millisecond
	src.opened = nil
	empty = fill(artifactFilesImportSlots)
	rr = m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "b.png", "shared/b.png"))
	empty()
	wantRefusal(t, rr, 504, "artifact_files_timeout")
	if len(src.opened) != 0 {
		t.Fatalf("copied without a place: %v", src.opened)
	}
}

// impatientServer is a real server whose ReadTimeout is far shorter than an
// import, as crewshipd's is.
func impatientServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 200 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func (src *artifactSourceStub) slow(ctx context.Context, crew, file string) (io.ReadCloser, error) {
	select {
	case <-time.After(700 * time.Millisecond):
		return src.open(ctx, crew, file)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestArtifactFilesImportOutlastsServerReadTimeout(t *testing.T) {
	send := func(t *testing.T, srv *httptest.Server, path, body string, header map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for name, value := range header {
			req.Header.Set(name, value)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	t.Run("person", func(t *testing.T) {
		m, src := filesMatrix(t)
		m.f.r.pages.crewFiles = src.slow
		srv := impatientServer(t, m.f.r)
		header := map[string]string{"Authorization": "Bearer " + m.tokens["author"]}
		url := artifactFilesURL + "?workspace_id=" + rbacWS
		if code, body := send(t, srv, url, filesAddBody(3, "fcrew", "a.png", "shared/a.png"), header); code != 200 {
			t.Fatalf("%d %s", code, body)
		}
		wantFiles(t, m, 4, 1)
		// The import's own limit answers, not the connection's.
		previous := artifactFilesImportTimeout
		t.Cleanup(func() { artifactFilesImportTimeout = previous })
		artifactFilesImportTimeout = 400 * time.Millisecond
		if code, body := send(t, srv, url, filesAddBody(4, "fcrew", "b.png", "shared/b.png"), header); code != 504 || !strings.Contains(body, "artifact_files_timeout") {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("agent", func(t *testing.T) {
		g, src, _ := artifactFilesRig(t)
		id := g.create(t, g.f.a.HumanUserID, "MEMBER", "slow-files")
		g.madeHere(t, id)
		g.start(t, id)
		g.router.pages.crewFiles = src.slow
		code, body := send(t, impatientServer(t, g.router), "/api/v1/internal/pages/artifact-tool",
			`{"operation":"artifact_files_add","slug":"slow-files","payload":{"base_version":1,"add":[{"path":"a.png","source":"/crew/shared/a.png"}]}}`,
			map[string]string{"Authorization": "Bearer " + g.runToken, "X-Internal-Token": g.crewTok})
		if code != 200 {
			t.Fatalf("%d %s", code, body)
		}
	})
}

// A caller who closes the connection ends the copying, and nothing stays.
func TestArtifactFilesImportEndsWithItsCaller(t *testing.T) {
	m, src := filesMatrix(t)
	copying, ended := make(chan struct{}), make(chan struct{})
	m.f.r.pages.crewFiles = func(ctx context.Context, crew, file string) (io.ReadCloser, error) {
		if file == "shared/a.png" {
			return src.open(ctx, crew, file)
		}
		close(copying)
		<-ctx.Done()
		close(ended)
		return nil, ctx.Err()
	}
	srv := impatientServer(t, m.f.r)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+artifactFilesURL+"?workspace_id="+rbacWS,
		strings.NewReader(filesAddBody(3, "fcrew", "a.png", "shared/a.png", "b.png", "shared/b.png")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.tokens["author"])
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := srv.Client().Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-copying:
	case <-done:
		t.Fatal("answered before the second file was read")
	}
	select {
	case <-ended:
		t.Fatal("the copying ended while the caller was still there")
	case <-time.After(500 * time.Millisecond):
	}
	leave()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the copying went on without its caller")
	}
	<-done
	srv.Close() // waits for the handler
	wantNothingStored(t, m)
}

// The cause the funnel names is the cause the caller reads.
func TestArtifactFilesNameTheCauseOfAnUnreadableSource(t *testing.T) {
	m, _ := filesMatrix(t)
	status := 0
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", status) }))
	m.f.r.pages.crewFiles = NewProxyHandler(m.f.db, newTestLogger(), sock).openCrewFile
	for _, c := range []struct {
		funnel, status int
		code, says     string
	}{
		{413, 413, "artifact_files_limit", "32.0 MiB"},
		{501, 409, "source_crew_outdated", "Restart the crew"},
		{409, 409, "source_unavailable", "Start the crew"},
	} {
		status = c.funnel
		body := wantRefusal(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "a.png", "shared/a.png")), c.status, c.code)
		if !strings.Contains(body["error"].(string), c.says) {
			t.Errorf("funnel %d says %q", c.funnel, body["error"])
		}
	}
}

// An agent attaches only what the person it works for may read as well.
func TestArtifactFilesAgentNeedsItsPersonsAccess(t *testing.T) {
	g, src, crew := artifactFilesRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "agent-person")
	g.madeHere(t, id)
	g.start(t, id)
	add := func(source string) *httptest.ResponseRecorder {
		return g.tool("artifact_files_add", "agent-person", fmt.Sprintf(`{"base_version":1,"add":[{"path":"a.png","source":%q}]}`, source))
	}
	refused := func(rr *httptest.ResponseRecorder) {
		t.Helper()
		if body := wantRefusal(t, rr, 403, "source_forbidden"); body["error"] != agentSourceRefusal {
			t.Errorf("message %q", body["error"])
		}
	}
	leave := func() { mustExec(t, g.f.rig.db, `DELETE FROM crew_members WHERE id='files-member'`) }
	// Lost while the file is copied.
	src.during = leave
	refused(add("/crew/shared/a.png"))
	if len(src.opened) != 1 {
		t.Fatalf("opened %v", src.opened)
	}
	// Absent from the start: nothing is opened.
	src.during = nil
	for _, source := range []string{"/crew/shared/a.png", "/output/principal-agent/b.png"} {
		refused(add(source))
	}
	if len(src.opened) != 1 {
		t.Fatalf("a refused source was opened: %v", src.opened)
	}
	var latest int
	if err := g.f.rig.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, id).Scan(&latest); err != nil || latest != 1 {
		t.Fatalf("a refused change was saved: version %d %v", latest, err)
	}
	// A grant to the one file is enough for that file.
	mustExec(t, g.f.rig.db, `INSERT INTO crew_file_grants(id,workspace_id,crew_id,user_id,storage_key,level) VALUES('fg',?,?,?,?,'viewer')`, g.f.a.WorkspaceID, crew, g.f.a.HumanUserID, "crews/"+crew+"/shared/a.png")
	refused(add("/output/principal-agent/b.png"))
	if rr := add("/crew/shared/a.png"); rr.Code != 200 {
		t.Fatalf("granted file: %d %s", rr.Code, rr.Body)
	}
}

// matrixPhotos attaches count files and returns their digests.
func matrixPhotos(t *testing.T, m *rbacMatrix, src *artifactSourceStub, count int) []string {
	t.Helper()
	var pairs []string
	for i := range count {
		name := fmt.Sprintf("shared/%03d.png", i)
		src.files["fcrew:"+name] = filesPNG + name
		pairs = append(pairs, fmt.Sprintf("photos/%03d.png", i), name)
	}
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", pairs...)), 200, "attach photos")
	var digests []string
	for _, f := range wantFiles(t, m, 4, count).Files {
		digests = append(digests, f.SHA256)
	}
	return digests
}

// A whole gallery loads while another request holds the write lock.
func TestArtifactFilesLoadWhileAWriterHoldsTheLock(t *testing.T) {
	m, src := filesMatrix(t)
	digests := matrixPhotos(t, m, src, maxArtifactFilesChange)
	m.f.db.SetMaxOpenConns(5)
	tx, err := m.f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE pages SET name='held' WHERE id=?`, m.page); err != nil {
		t.Fatal(err)
	}
	// Shorter than the database's own wait for the lock.
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var wait sync.WaitGroup
	for _, sha := range digests {
		wait.Add(1)
		go func() {
			defer wait.Done()
			req := httptest.NewRequest("GET", artifactFilesURL+"/"+sha+rbacQ, nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+m.tokens["author"])
			rec := httptest.NewRecorder()
			m.f.r.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Errorf("%s: %d %.200s", sha, rec.Code, rec.Body)
			}
		}()
	}
	wait.Wait()
}

// An administrator's look at a gallery is one record, made before the first
// byte leaves the server; without the record nothing is served.
func TestArtifactFilesAdministratorReadIsRecordedOnce(t *testing.T) {
	m, src := filesMatrix(t)
	digests := matrixPhotos(t, m, src, 3)
	now := time.Now()
	previous := artifactReadAuditNow
	t.Cleanup(func() { artifactReadAuditNow = previous })
	artifactReadAuditNow = func() time.Time { return now }
	records := func(want int, when string) {
		t.Helper()
		if got := m.audits("wsadmin"); got != want {
			t.Fatalf("%s: %d records, want %d", when, got, want)
		}
	}
	base := m.audits("wsadmin")

	mustExec(t, m.f.db, `CREATE TRIGGER refuse_audit BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	for _, path := range []string{"", "/" + digests[0]} {
		if rr := m.do("wsadmin", "GET", artifactFilesURL+path, ""); rr.Code < 400 || strings.Contains(rr.Body.String(), "photos/") || strings.Contains(rr.Body.String(), "PNG") {
			t.Fatalf("served %q without a record: %d %.200s", path, rr.Code, rr.Body)
		}
	}
	mustExec(t, m.f.db, `DROP TRIGGER refuse_audit`)

	// Two first downloads at the same time.
	m.f.db.SetMaxOpenConns(5)
	var wait sync.WaitGroup
	start := make(chan struct{})
	for _, sha := range digests[:2] {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			if rr := m.do("wsadmin", "GET", artifactFilesURL+"/"+sha, ""); rr.Code != 200 {
				t.Errorf("concurrent download: %d %.200s", rr.Code, rr.Body)
			}
		}()
	}
	close(start)
	wait.Wait()
	records(base+1, "two first downloads")
	for _, path := range []string{"", "/" + digests[2], "/" + digests[0] + "?version=4"} {
		wantCode(t, m.do("wsadmin", "GET", artifactFilesURL+path, ""), 200, "same version "+path)
	}
	records(base+1, "the same version")
	var named int
	if err := m.f.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE user_id='wsadmin' AND entity_id=? AND json_extract(metadata,'$.version')='4'`, m.page).Scan(&named); err != nil || named != 1 {
		t.Fatalf("records naming version 4: %d %v", named, err)
	}

	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "new.png", "shared/b.png")), 200, "next version")
	wantCode(t, m.do("wsadmin", "GET", artifactFilesURL, ""), 200, "list the next version")
	records(base+2, "another version")
	now = now.Add(artifactReadAuditWindow)
	wantCode(t, m.do("wsadmin", "GET", artifactFilesURL, ""), 200, "list later")
	records(base+3, "a later window")
	// The window saves records, never the check.
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='wsadmin' AND workspace_id=?`, rbacWS)
	for _, path := range []string{"", "/" + digests[0], "/" + digests[0] + "?version=4"} {
		if rr := m.do("wsadmin", "GET", artifactFilesURL+path, ""); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("a former administrator still reads %q: %d", path, rr.Code)
		}
	}
	records(base+3, "a former administrator")
	// Reads that need no administrator right leave no record.
	wantCode(t, m.do("author", "GET", artifactFilesURL+"/"+digests[0], ""), 200, "owner")
	if got := m.audits("author"); got != 0 {
		t.Fatalf("the owner's own reads were recorded %d times", got)
	}
}
