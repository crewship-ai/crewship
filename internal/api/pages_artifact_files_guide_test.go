package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
)

// TestArtifactFilesGuideExampleReachesReaders walks the App guide's own
// example: publish the screen, attach the files it names, share, and read them
// as a member and as a Guest. The browser half, the same HTML in the preview,
// is e2e/artifact-version-files.browser.mjs.
func TestArtifactFilesGuideExampleReachesReaders(t *testing.T) {
	guide, err := kindguide.Lookup("app")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(guide.Content, "## Photos and documents")
	example := regexp.MustCompile("(?s)```html\n(.*?)```").FindStringSubmatch(section)
	if !found || example == nil {
		t.Fatal("the App guide has no photo example")
	}
	m, src := filesMatrix(t)
	content := map[string]string{}
	var pairs []string
	for _, ref := range regexp.MustCompile(`(?:src|href)="([^"]+)"`).FindAllStringSubmatch(example[1], -1) {
		body := "\xff\xd8\xff\xe0" + strings.Repeat("j", 600) + ref[1]
		if strings.HasSuffix(ref[1], ".pdf") {
			body = filesPDF
		}
		content[ref[1]] = body
		src.files["fcrew:shared/trip/"+ref[1]] = body
		pairs = append(pairs, ref[1], "shared/trip/"+ref[1])
	}
	if len(content) != 3 {
		t.Fatalf("example names %v", pairs)
	}
	publish, _ := json.Marshal(map[string]any{"base_version": 3, "entrypoint": "index.html",
		"files": []map[string]string{{"path": "index.html", "media_type": "text/html", "content": "<!doctype html>" + example[1]}}})
	const page = "/api/v1/pages/matrix/artifact"
	wantCode(t, m.do("author", "POST", page+"/versions", string(publish)), 200, "publish the screen")
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", pairs...)), 200, "attach the files")

	type snapshot struct {
		Manifest struct {
			Version int64 `json:"version"`
			Files   []struct {
				Content string `json:"content"`
			} `json:"files"`
		} `json:"manifest"`
		AttachedFiles []artifactFileEntry `json:"attached_files"`
	}
	read := func(user string) (out snapshot) {
		t.Helper()
		rr := m.do(user, "GET", page, "")
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %.300s", user, rr.Code, rr.Body)
		}
		return out
	}
	for _, user := range []string{"reader", "guest"} {
		if before := read(user); before.Manifest.Version != 2 || len(before.AttachedFiles) != 0 {
			t.Fatalf("%s saw the files before they were shared: %+v", user, before.AttachedFiles)
		}
	}
	wantCode(t, m.do("author", "POST", page+"/share", `{"base_version":5,"version":5}`), 200, "share")
	for _, user := range []string{"reader", "guest"} {
		got := read(user)
		if got.Manifest.Version != 5 || len(got.Manifest.Files) != 1 || !strings.Contains(got.Manifest.Files[0].Content, `src="photos/a.jpg"`) || len(got.AttachedFiles) != len(content) {
			t.Fatalf("%s sees version %d with %+v", user, got.Manifest.Version, got.AttachedFiles)
		}
		for _, file := range got.AttachedFiles {
			rr := m.do(user, "GET", artifactFilesURL+"/"+file.SHA256+"?version=5", "")
			if !file.Inline || rr.Code != 200 || rr.Body.String() != content[file.Path] || rr.Header().Get("Content-Type") != file.MediaType {
				t.Errorf("%s %s: inline=%v %d %s", user, file.Path, file.Inline, rr.Code, rr.Header().Get("Content-Type"))
			}
		}
	}
}
