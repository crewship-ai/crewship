package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// newAppPreviewRig has an App with version 1 shared and version 2 not.
func newAppPreviewRig(t *testing.T) contentPreviewRig {
	t.Helper()
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "true")
	f, h, owner := craftNativeHTTPFixture(t)
	mustExec(t, f.db, `DELETE FROM craft_native_documents WHERE page_id='native-page'`)
	d := newCraftNativeDocumentsHTTP(h, nil)
	d.previews = newContentPreviews(f.db, newTestLogger(), nil)
	h.pages.storagePath = t.TempDir()
	rig := contentPreviewRig{f, d, owner}
	rig.publish(t, 0, appFiles("shared"))
	if err := rig.projects().Share(t.Context(), artifacts.VersionKey{WorkspaceID: f.wsID, PageID: "native-page"}, 1, 1, rig.allow); err != nil {
		t.Fatal(err)
	}
	rig.publish(t, 1, appFiles("private"))
	return rig
}

func appFiles(text string) map[string]string {
	return map[string]string{
		"index.html":   `<link rel="stylesheet" href="css/site.css"><h1>` + text + `</h1><img src="photos/a.png"><img src="../secret.png"><img src="https://example.com/x.png"><script>run()</script>`,
		"css/site.css": "h1{color:red}", "css/unused.css": "p{}", "notes.html": "another page", "data.json": "{}",
	}
}

func (rig contentPreviewRig) projects() *artifacts.VersionStore {
	return artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true})
}

func (rig contentPreviewRig) publish(t *testing.T, base int64, files map[string]string) {
	t.Helper()
	in := map[string]artifacts.VersionFile{}
	for name, content := range files {
		media := map[string]string{".html": "text/html", ".css": "text/css", ".json": "application/json"}[filepath.Ext(name)]
		in[name] = artifacts.VersionFile{Content: []byte(content), MediaType: media}
	}
	if _, err := rig.projects().Apply(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, artifacts.VersionRequest{BaseVersion: base, EntryPoint: "index.html", Files: in}, rig.allow); err != nil {
		t.Fatal(err)
	}
}

// attach adds a stored file to one version. size 0 stores content as it is;
// otherwise the record claims that size and nothing is stored.
func (rig contentPreviewRig) attach(t *testing.T, version int64, name, mediaType, content string, size int64) {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])
	if size == 0 {
		size = int64(len(content))
		blob, err := attachmentBlobPath(rig.d.human.pages.storagePath, rig.wsID, sha)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blob, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, rig.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,'native-page',?,?)`, rig.wsID, sha, size)
	mustExec(t, rig.db, `INSERT INTO artifact_version_files(workspace_id,page_id,version,path,sha256,media_type) VALUES(?,'native-page',?,?,?,?)`, rig.wsID, version, name, sha, mediaType)
}

func (rig contentPreviewRig) app(t *testing.T, ctx context.Context, version, text string) appPreviewBody {
	t.Helper()
	code, out := rig.get(t, ctx)
	var body appPreviewBody
	if code != 200 || out.State != "ready" || out.Kind != "app" || out.Version != version || json.Unmarshal(out.Body, &body) != nil {
		t.Fatalf("%d %+v", code, out)
	}
	if body.Entrypoint != "index.html" || len(body.Files) != 2 || body.Files[0].Path != "css/site.css" || body.Files[1].Path != "index.html" || !strings.Contains(body.Files[1].Content, "<h1>"+text+"</h1>") {
		t.Fatalf("version %s: %+v", version, body)
	}
	return body
}

func (rig contentPreviewRig) auditRows(t *testing.T) (n int) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT count(*) FROM audit_logs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

func TestAppPreviewFollowsTheReadersVersion(t *testing.T) {
	rig := newAppPreviewRig(t)
	rig.attach(t, 1, "photos/a.png", "image/png", "shared picture", 0)
	rig.attach(t, 2, "photos/a.png", "image/png", "private picture", 0)
	rig.attach(t, 2, "photos/b.png", "image/png", "a picture the page does not show", 0)
	for name, tc := range map[string]struct {
		ctx                    context.Context
		version, text, picture string
	}{
		"owner":   {rig.owner, "2", "private", "private picture"},
		"editor":  {craftNativePreviewPeer(t, rig.pagesTransferRig, "write"), "2", "private", "private picture"},
		"reader":  {craftNativePreviewPeer(t, rig.pagesTransferRig, "read"), "1", "shared", "shared picture"},
		"comment": {craftNativePreviewPeer(t, rig.pagesTransferRig, "comment"), "1", "shared", "shared picture"},
	} {
		body := rig.app(t, tc.ctx, tc.version, tc.text)
		if len(body.Images) != 1 || body.Images[0].Path != "photos/a.png" || string(body.Images[0].Content) != tc.picture {
			t.Fatalf("%s: images %+v", name, body.Images)
		}
		if name == "owner" {
			continue
		}
		mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id=?`, UserFromContext(tc.ctx).ID)
		if code, _ := rig.get(t, tc.ctx); code != 404 {
			t.Fatalf("%s after revocation: %d", name, code)
		}
	}
}

func TestAppPreviewWithoutASharedVersion(t *testing.T) {
	rig := newAppPreviewRig(t)
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id='native-page'`)
	if code, _ := rig.get(t, craftNativePreviewPeer(t, rig.pagesTransferRig, "read")); code != 404 {
		t.Fatalf("a reader learned of an unshared version: %d", code)
	}
	rig.app(t, rig.owner, "2", "private")
}

func TestAppPreviewNeverUsesTheAdministratorsRight(t *testing.T) {
	rig := newAppPreviewRig(t)
	before := rig.auditRows(t)
	admin := craftNativeVersionsMember(t, rig.pagesTransferRig, "app-admin", "Admin", "ADMIN", "")
	for private := range 2 {
		mustExec(t, rig.db, `UPDATE pages SET private_audience=? WHERE id='native-page'`, private)
		if code, _ := rig.get(t, admin); code != 404 {
			t.Fatalf("admin, private %d: %d", private, code)
		}
	}
	mustExec(t, rig.db, `UPDATE pages SET private_audience=0 WHERE id='native-page'`)
	// Shared with the whole workspace, an administrator sees what a member does.
	mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-page','user','app-admin','read',?)`, rig.userID)
	rig.app(t, admin, "1", "shared")
	if after := rig.auditRows(t); after != before {
		t.Fatalf("previews wrote %d audit rows", after-before)
	}
}

func TestAppPreviewLimitsAreNoPreview(t *testing.T) {
	big := func(n int) string { return strings.Repeat("x", n) }
	many := appFiles("many")
	for i := range artifacts.OpeningPageMaxFiles {
		name := "css/" + strings.Repeat("a", i+1) + ".css"
		many[name], many["index.html"] = "p{}", many["index.html"]+`<link rel=stylesheet href="`+name+`">`
	}
	page, style := appFiles("x"), appFiles("x")
	page["index.html"] += big(artifacts.OpeningPageMaxSource)
	style["css/site.css"] = big(artifacts.OpeningPageMaxSource)
	unused := appFiles("fine")
	unused["css/unused.css"] = big(artifacts.OpeningPageMaxSource)
	for name, tc := range map[string]struct {
		files map[string]string
		image int64
		state string
	}{
		"page":              {page, 0, "unsupported"},
		"stylesheet":        {style, 0, "unsupported"},
		"files":             {many, 0, "unsupported"},
		"image":             {appFiles("x"), artifacts.OpeningPageMaxImages + 1, "unsupported"},
		"an unused file":    {unused, 0, "ready"},
		"a lost image file": {appFiles("fine"), 10, "ready"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newAppPreviewRig(t)
			rig.publish(t, 2, tc.files)
			if tc.image > 0 {
				rig.attach(t, 3, "photos/a.png", "image/png", name, tc.image)
			}
			if code, out := rig.get(t, rig.owner); code != 200 || out.State != tc.state || out.Kind != "app" || out.Version != "3" || (out.Body == nil) != (tc.state == "unsupported") {
				t.Fatalf("%d %+v", code, out)
			}
		})
	}
}

func TestAppPreviewNamesPagesFilledFromData(t *testing.T) {
	for file, kind := range map[string]string{"deck.json": "slides", "dashboard.json": "dashboard"} {
		rig := newAppPreviewRig(t)
		files := appFiles("x")
		files[file] = "{}"
		rig.publish(t, 2, files)
		if code, out := rig.get(t, rig.owner); code != 200 || out.State != "unsupported" || out.Kind != kind || out.Body != nil {
			t.Fatalf("%s: %d %+v", file, code, out)
		}
	}
}

func TestAppPreviewIsDataAndNeverADocument(t *testing.T) {
	rig := newAppPreviewRig(t)
	rig.attach(t, 2, "photos/a.png", "text/html", "<script>1</script>", 0)
	w := rig.raw(rig.owner)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if body := w.Body.String(); strings.Contains(body, "<script") || strings.Contains(body, `"images"`) || strings.Contains(body, "notes.html") || strings.Contains(body, "unused.css") {
		t.Fatalf("more than the page needs, or markup outside JSON strings: %s", body)
	}
}
