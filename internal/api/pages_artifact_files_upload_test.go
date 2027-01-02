package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// uploadForm is the form of one upload: names and contents in pairs.
func uploadForm(t *testing.T, base int, pairs ...string) (body []byte, contentType string) {
	t.Helper()
	add := []map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		add = append(add, map[string]any{"path": pairs[i]})
	}
	change, _ := json.Marshal(map[string]any{"base_version": base, "add": add})
	var out bytes.Buffer
	form := multipart.NewWriter(&out)
	if err := form.WriteField("change", string(change)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(pairs); i += 2 {
		part, err := form.CreateFormFile("file", "from-my-phone.bin")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, pairs[i])
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), form.FormDataContentType()
}

func (m *rbacMatrix) upload(user string, body []byte, contentType string) *httptest.ResponseRecorder {
	m.f.t.Helper()
	return m.uploadTo(user, artifactFilesURL, body, contentType)
}

func (m *rbacMatrix) uploadTo(user, path string, body []byte, contentType string) *httptest.ResponseRecorder {
	m.f.t.Helper()
	req := httptest.NewRequest("POST", path+"?workspace_id="+rbacWS, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+m.tokens[user])
	rr := httptest.NewRecorder()
	m.f.r.ServeHTTP(rr, req)
	return rr
}

func (m *rbacMatrix) uploadPairs(user string, base int, pairs ...string) *httptest.ResponseRecorder {
	m.f.t.Helper()
	body, contentType := uploadForm(m.f.t, base, pairs...)
	return m.upload(user, body, contentType)
}

// noStagedFiles: nothing of a refused upload stays on the disk.
func noStagedFiles(t *testing.T, m *rbacMatrix) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(m.f.r.pages.storagePath, "attachments"), func(name string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			t.Errorf("%s stayed", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestArtifactFilesUploadReplacesAFile(t *testing.T) {
	m, src := filesMatrix(t)
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "docs/offer.pdf", "shared/plan.pdf")), 200, "attach")
	old := wantFiles(t, m, 4, 1).Files[0]
	opened := len(src.opened)

	mine := filesPDF + "mine"
	var receipt artifactFilesReceipt
	rr := m.uploadPairs("author", 4, "docs/offer.pdf", mine, "models/garden.glb", modelGLB(""), "docs/plan.dxf", "0\nSECTION\n")
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &receipt) != nil || receipt.Version != 5 || receipt.Added != 3 {
		t.Fatalf("upload: %d %s", rr.Code, rr.Body)
	}
	if len(src.opened) != opened {
		t.Fatal("an upload read a crew")
	}
	// A lost answer: the same files again make no second version.
	if rr = m.uploadPairs("author", 4, "docs/offer.pdf", mine, "models/garden.glb", modelGLB(""), "docs/plan.dxf", "0\nSECTION\n"); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &receipt) != nil || receipt.Version != 5 || !receipt.Replayed {
		t.Fatalf("replay: %d %s", rr.Code, rr.Body)
	}
	for _, f := range wantFiles(t, m, 5, 3).Files {
		want := map[string]string{"docs/offer.pdf": "application/pdf", "models/garden.glb": "model/gltf-binary", "docs/plan.dxf": "application/octet-stream"}[f.Path]
		if f.MediaType != want || f.Source != nil {
			t.Errorf("%s: type %s, source %+v", f.Path, f.MediaType, f.Source)
		}
		if f.Path == "docs/offer.pdf" {
			if got := m.do("author", "GET", artifactFilesURL+"/"+f.SHA256, ""); got.Body.String() != mine {
				t.Errorf("the new offer reads %q", got.Body)
			}
		}
	}
	// The version before keeps its own file.
	if got := m.do("author", "GET", artifactFilesURL+"/"+old.SHA256+"?version=4", ""); got.Code != 200 || got.Body.String() != filesPDF {
		t.Fatalf("the old offer: %d", got.Code)
	}
}

func TestArtifactFilesUploadNeedsAPersonWhoMayEdit(t *testing.T) {
	m, _ := filesMatrix(t)
	for _, user := range []string{"reader", "commenter", "guest"} {
		if rr := m.uploadPairs(user, 3, "docs/a.pdf", filesPDF); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s: %d %s", user, rr.Code, rr.Body)
		}
	}
	wantFiles(t, m, 3, 0)
	noStagedFiles(t, m)
	wantCode(t, m.uploadPairs("editor", 3, "docs/a.pdf", filesPDF), 200, "editor")
}

func TestArtifactFilesUploadRefuses(t *testing.T) {
	m, _ := filesMatrix(t)
	jpeg := "\xff\xd8\xff\xe0" + strings.Repeat("j", 600)
	for name, c := range map[string]struct {
		base    int
		path    string
		content string
		status  int
		code    string
	}{
		"an old version":           {2, "docs/a.pdf", filesPDF, 409, "artifact_version_conflict"},
		"another file as a PDF":    {3, "docs/a.pdf", "<script>1</script>", 422, "file_type"},
		"an empty file":            {3, "docs/a.pdf", "", 422, "file_type"},
		"half of a photo":          {3, "photos/a.jpg", jpeg, 422, "photo_damaged"},
		"a photo by another name":  {3, "docs/a.bin", jpeg, 422, "file_type"},
		"a photo from an iPhone":   {3, "photos/a.jpg", "\x00\x00\x00\x18ftypheic" + strings.Repeat("h", 600), 422, "photo_heic"},
		"words as a photo":         {3, "photos/a.jpg", "<script>1</script>", 422, "photo_type"},
		"a model with an address":  {3, "models/a.glb", modelGLB(`,"uri":"https://evil.example/a.bin"`), 422, "model_refused"},
		"a path outside the files": {3, "../a.pdf", filesPDF, 422, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rr := m.uploadPairs("author", c.base, c.path, c.content)
			if c.code == "" {
				if rr.Code < 400 || rr.Code > 499 {
					t.Fatalf("%d %s", rr.Code, rr.Body)
				}
				return
			}
			if text, _ := wantRefusal(t, rr, c.status, c.code)["error"].(string); c.status == 422 && !strings.Contains(text, "Nothing was saved") {
				t.Errorf("says %q", text)
			}
		})
	}
	form := func(change string, parts ...string) *httptest.ResponseRecorder {
		var out bytes.Buffer
		w := multipart.NewWriter(&out)
		_ = w.WriteField("change", change)
		for _, content := range parts {
			part, _ := w.CreateFormFile("file", "a.pdf")
			_, _ = io.WriteString(part, content)
		}
		_ = w.Close()
		return m.upload("author", out.Bytes(), w.FormDataContentType())
	}
	named := `{"base_version":3,"add":[{"path":"a.pdf"}]}`
	wantRefusal(t, form(named), 400, "upload_incomplete")
	wantRefusal(t, form(named, filesPDF, filesPDF), 400, "upload_incomplete")
	for _, change := range []string{`{"base_version":3}`, `{"base_version":3,"add":[{"path":"a.pdf","source":{"crew_id":"fcrew","path":"shared/plan.pdf"}}]}`, `[]`} {
		if rr := form(change, filesPDF); rr.Code < 400 || rr.Code > 499 {
			t.Errorf("%s: %d %s", change, rr.Code, rr.Body)
		}
	}
	// The connection ended in the middle of the file.
	body, contentType := uploadForm(t, 3, "a.pdf", filesPDF)
	wantRefusal(t, m.upload("author", body[:len(body)-60], contentType), 400, "upload_incomplete")
	wantFiles(t, m, 3, 0)
	noStagedFiles(t, m)
}

func TestArtifactFilesUploadLimits(t *testing.T) {
	m, _ := filesMatrix(t)
	big := filesPDF + strings.Repeat("x", 32<<20)
	if got := wantRefusal(t, m.uploadPairs("author", 3, "a.pdf", big), 413, "artifact_files_limit"); got["limit"] != "file_bytes" {
		t.Errorf("one file: %v", got)
	}
	most := filesPDF + strings.Repeat("x", 30<<20)
	if got := wantRefusal(t, m.uploadPairs("author", 3, "a.pdf", most, "b.pdf", most, "c.pdf", most), 413, "artifact_files_limit"); got["limit"] != "change_bytes" {
		t.Errorf("one change: %v", got)
	}
	wantFiles(t, m, 3, 0)
	noStagedFiles(t, m)
	// JSON keeps the ordinary limit of the API.
	wantCode(t, m.do("author", "POST", artifactFilesURL, strings.Repeat(" ", int(maxAPIBodyBytes)+1)), 413, "a large JSON body")
}

// A phone sends slowly, and the server's own read timeout must not end it.
func TestArtifactFilesUploadOutlastsServerReadTimeout(t *testing.T) {
	m, _ := filesMatrix(t)
	srv := impatientServer(t, m.f.r)
	body, contentType := uploadForm(t, 3, "docs/a.pdf", filesPDF+strings.Repeat("x", 4000))
	pr, pw := io.Pipe()
	go func() {
		for i := range 5 {
			time.Sleep(120 * time.Millisecond)
			if _, err := pw.Write(body[i*len(body)/5 : (i+1)*len(body)/5]); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()
	req, err := http.NewRequest("POST", srv.URL+artifactFilesURL+"?workspace_id="+rbacWS, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+m.tokens["author"])
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	wantFiles(t, m, 4, 1)
}
