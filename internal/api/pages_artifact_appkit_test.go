package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const appKitHero = `{"schema_version":1,"title":"Houses","screens":[{"id":"home","title":"Home","blocks":[{"id":"top","type":"hero","title":"Houses","image":{"file":"photos/a.jpg","alt":"A house"}}]}]}`

func appKitFiles(app string) string {
	return fmt.Sprintf(`"entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":%q}]}`, app)
}

type appKitReply struct {
	Version  int64    `json:"version"`
	Code     string   `json:"code"`
	Error    string   `json:"error"`
	Missing  []string `json:"missing"`
	Problems []struct{ Path, Message string }
	Warnings []struct{ Path, Message string }
}

func TestAppKitIsCheckedOnEverySave(t *testing.T) {
	h, _, owner, call := artifactProjectFixture(t)
	reply := func(method, path, body string, code int) (out appKitReply) {
		t.Helper()
		w := call(owner, method, path, body)
		if w.Code != code || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d, want %d: %s", path, w.Code, code, w.Body)
		}
		return out
	}
	broken := strings.NewReplacer(`"hero"`, `"heroe"`, `"id":"home"`, `"id":"Home"`).Replace(appKitHero)

	refused := reply("POST", "artifacts", `{"slug":"three-screens","name":"Houses",`+appKitFiles(broken), 400)
	if refused.Code != "app_invalid" || len(refused.Problems) != 2 || refused.Problems[0].Path != "screens[0].id" || !strings.Contains(refused.Error, "screens[0].blocks[0].type") {
		t.Fatalf("create: %+v", refused)
	}
	var pages int
	if err := h.db.QueryRow(`SELECT count(*) FROM pages WHERE slug='three-screens'`).Scan(&pages); err != nil || pages != 0 {
		t.Fatalf("a refused App left %d pages (%v)", pages, err)
	}

	created := reply("POST", "artifacts", `{"slug":"three-screens","name":"Houses",`+appKitFiles(appKitHero), 201)
	if len(created.Warnings) != 1 || created.Warnings[0].Path != "screens[0].blocks[0].image.file" {
		t.Fatalf("create warnings: %+v", created)
	}
	if out := reply("POST", "three-screens/artifact/versions", `{"base_version":1,`+appKitFiles(broken), 400); out.Code != "app_invalid" {
		t.Fatalf("publish: %+v", out)
	}
	if out := reply("POST", "three-screens/artifact/versions", `{"base_version":1,`+appKitFiles(strings.Replace(appKitHero, `"title":"Houses"`, `"title":"Homes"`, 1)), 200); out.Version != 2 || len(out.Warnings) != 1 {
		t.Fatalf("publish warnings: %+v", out)
	}
}

func TestAppKitWithMissingFilesIsNotShared(t *testing.T) {
	h, ws, owner, call := artifactProjectFixture(t)
	if w := call(owner, "POST", "artifacts", `{"slug":"three-screens","name":"Houses",`+appKitFiles(appKitHero)); w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var page string
	if err := h.db.QueryRow(`SELECT id FROM pages WHERE slug='three-screens'`).Scan(&page); err != nil {
		t.Fatal(err)
	}
	state := func() (shared, private, audits int) {
		t.Helper()
		if err := h.db.QueryRow(`SELECT h.shared_version,p.private_audience,(SELECT count(*) FROM audit_logs WHERE action='artifact.project_shared' AND entity_id=p.id) FROM pages p JOIN artifact_version_heads h ON h.page_id=p.id WHERE p.id=?`, page).Scan(&shared, &private, &audits); err != nil {
			t.Fatal(err)
		}
		return
	}
	w := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`)
	var out appKitReply
	if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != "app_files_missing" || len(out.Missing) != 1 || out.Missing[0] != "photos/a.jpg" {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	if shared, private, audits := state(); shared != 0 || private != 1 || audits != 0 {
		t.Fatalf("a refused share changed the App: %d %d %d", shared, private, audits)
	}

	// Someone who read an older state is told that first.
	if w = call(owner, "POST", "three-screens/artifact/share", `{"base_version":2,"version":1}`); w.Code != 409 || !strings.Contains(w.Body.String(), "artifact_version_conflict") {
		t.Fatalf("stale share: %d %s", w.Code, w.Body)
	}

	digest := strings.Repeat("a", 64)
	mustExec(t, h.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,3)`, ws, page, digest)
	mustExec(t, h.db, `INSERT INTO artifact_version_files(workspace_id,page_id,version,path,sha256,media_type) VALUES(?,?,1,'photos/a.jpg',?,'image/jpeg')`, ws, page, digest)
	if w = call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); w.Code != 200 {
		t.Fatalf("share with the file: %d %s", w.Code, w.Body)
	}
	if shared, private, audits := state(); shared != 1 || private != 0 || audits != 1 {
		t.Fatalf("share: %d %d %d", shared, private, audits)
	}
	if strings.Contains(w.Body.String(), "warnings") {
		t.Fatalf("a real picture: %s", w.Body)
	}
}

// The server decides what a file is when it is attached. Something else under a
// picture's name is still shared, and its owner is told which one it is.
func TestAppKitShareNamesAPictureThatIsNotOne(t *testing.T) {
	m, src := filesMatrix(t)
	src.files["fcrew:shared/words.png"] = "only words, whatever the name says"
	app := strings.ReplaceAll(appKitHero, "photos/a.jpg", "photos/real.png")
	app = strings.Replace(app, `"blocks":[`, `"blocks":[{"id":"words","type":"hero","title":"Words","image":{"file":"photos/words.png","alt":"Words"}},`, 1)
	wantCode(t, m.do("author", "POST", "/api/v1/pages/matrix/artifact/versions", `{"base_version":3,`+appKitFiles(app)), 200, "publish the App")
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "photos/real.png", "shared/a.png", "photos/words.png", "shared/words.png")), 200, "attach the files")

	w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/share", `{"base_version":5,"version":5}`)
	var out appKitReply
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Warnings) != 1 || out.Warnings[0].Path != "screens[0].blocks[0].image.file" {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
}

// A version can be older than the check, or come back by a restore: neither
// makes it fit for readers.
func TestAppKitShareRepeatsTheWholeCheck(t *testing.T) {
	h, _, owner, call := artifactProjectFixture(t)
	plain := `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`
	if w := call(owner, "POST", "artifacts", `{"slug":"three-screens","name":"Houses",`+appKitFiles(plain)); w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var manifest, content string
	if err := h.db.QueryRow(`SELECT v.manifest_json,b.content FROM artifact_versions v JOIN artifact_version_blobs b ON b.page_id=v.page_id`).Scan(&manifest, &content); err != nil {
		t.Fatal(err)
	}
	share := func(name, says string) {
		t.Helper()
		w := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`)
		var out appKitReply
		if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != "app_invalid" || len(out.Problems) == 0 || !strings.Contains(out.Error, says) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	for name, test := range map[string][2]string{
		"later format": {`{"schema_version":2}`, "newer than this Crewship"},
		"broken JSON":  {`{`, "not valid JSON"},
		"too large":    {`{"title":"` + strings.Repeat("a", 128<<10) + `"}`, "too large"},
	} {
		mustExec(t, h.db, `UPDATE artifact_version_blobs SET content=?`, []byte(test[0]))
		share(name, test[1])
	}
	mustExec(t, h.db, `UPDATE artifact_version_blobs SET content=?`, []byte(content))
	hash := manifest[strings.Index(manifest, `"hash":"`)+8:][:64]
	mustExec(t, h.db, `UPDATE artifact_versions SET manifest_json=?`, `{"entry_point":"app.json","files":{"app.json":{"hash":"`+hash+`","media_type":"application/json"},"index.html":{"hash":"`+hash+`","media_type":"text/html"}}}`)
	share("HTML beside it", "second way to show the App")
	var shared int
	if err := h.db.QueryRow(`SELECT shared_version FROM artifact_version_heads`).Scan(&shared); err != nil || shared != 0 {
		t.Fatalf("shared %d %v", shared, err)
	}
	// Bringing it back is still allowed.
	if w := call(owner, "POST", "three-screens/artifact/restore", `{"base_version":1,"version":1}`); w.Code != 200 {
		t.Fatalf("restore %d %s", w.Code, w.Body)
	}
}

func TestAppKitIsNotSavedBesideHTML(t *testing.T) {
	_, _, owner, call := artifactProjectFixture(t)
	body := `{"slug":"three-screens","name":"Two",` + strings.TrimSuffix(appKitFiles(appKitHero), "]}") + `,{"path":"index.html","media_type":"text/html","content":"<h1>Old</h1>"}]}`
	if w := call(owner, "POST", "artifacts", body); w.Code != 400 || !strings.Contains(w.Body.String(), "app_invalid") || !strings.Contains(w.Body.String(), "second way to show the App") {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
}

// An App with its own screens may carry a file named app.json for itself.
func TestAppKitLeavesHTMLAppsAlone(t *testing.T) {
	_, _, owner, call := artifactProjectFixture(t)
	body := `{"slug":"three-screens","name":"Own",` +
		`"entrypoint":"index.html","files":[{"path":"index.html","media_type":"text/html","content":"<h1 id=a>Own</h1>"},{"path":"app.json","media_type":"application/json","content":"{\"anything\":true}"}]}`
	w := call(owner, "POST", "artifacts", body)
	if w.Code != 201 || strings.Contains(w.Body.String(), "warnings") {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	if w = call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); w.Code != 200 {
		t.Fatalf("share %d %s", w.Code, w.Body)
	}
}
