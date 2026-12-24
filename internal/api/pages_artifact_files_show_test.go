package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color/palette"
	"image/gif"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/photo"
)

func (m *rbacMatrix) addShown(user string, base int64, name, content, show string) *httptest.ResponseRecorder {
	m.f.t.Helper()
	quoted, _ := json.Marshal(name)
	var out bytes.Buffer
	form := multipart.NewWriter(&out)
	_ = form.WriteField("change", fmt.Sprintf(`{"base_version":%d,"message":"Add","add":[{"path":%s}],"show":%s}`, base, quoted, show))
	part, err := form.CreateFormFile("file", "x")
	if err != nil {
		m.f.t.Fatal(err)
	}
	_, _ = io.WriteString(part, content)
	_ = form.Close()
	return m.upload(user, out.Bytes(), form.FormDataContentType())
}

func shownReceipt(t *testing.T, rr *httptest.ResponseRecorder) (out artifactFilesReceipt) {
	t.Helper()
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		t.Fatalf("add: %d %s", rr.Code, rr.Body)
	}
	return out
}

func (m *clientMatrix) appSource(user string, version int64) string {
	m.f.t.Helper()
	var view struct {
		Manifest struct {
			Files []struct{ Path, Content string } `json:"files"`
		} `json:"manifest"`
	}
	rr := m.must(user, "GET", fmt.Sprintf("/api/v1/pages/matrix/artifact?version=%d", version), "", 200)
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		m.f.t.Fatal(err)
	}
	for _, file := range view.Manifest.Files {
		if file.Path == "app.json" {
			return file.Content
		}
	}
	m.f.t.Fatalf("no app.json: %s", rr.Body)
	return ""
}

func TestAddedFileIsShownInOneVersion(t *testing.T) {
	m := newClientMatrix(t)
	before, source := m.latest(), m.appSource("author", m.latest())
	const show = `{"title":"  Nabídka 2027 ","after":"plan"}`
	got := shownReceipt(t, m.addShown("editor", before, `C:\Moje\Nabi`+"\u0301"+`dka?.pdf`, filesPDF+"n", show))
	if got.Version != before+1 || m.latest() != before+1 || got.Path != "docs/Nabídka-.pdf" || got.Screen != "home" || got.HasClients {
		t.Fatalf("receipt %+v", got)
	}
	if want := `{"id":"file","type":"file","title":"Nabídka 2027","file":"docs/Nabídka-.pdf"}`; !strings.Contains(m.appSource("author", got.Version), want) {
		t.Fatalf("app.json: %s", m.appSource("author", got.Version))
	}
	// What readers have, the version before and what clients have stay.
	if m.count(`SELECT shared_version FROM artifact_version_heads WHERE page_id=?`, m.page) != int(m.shared) || m.appSource("author", before) != source {
		t.Error("an earlier or the shared version changed")
	}
	if n := m.count(`SELECT count(*) FROM artifact_client_releases WHERE page_id=? AND version=?`, m.page, m.shared); n != 1 {
		t.Error("the approved version changed")
	}
	// A lost answer: the same request again is the same version.
	if again := shownReceipt(t, m.addShown("editor", before, `C:\Moje\Nabi`+"\u0301"+`dka?.pdf`, filesPDF+"n", show)); !again.Replayed || again.Version != got.Version || again.Path != got.Path || m.latest() != got.Version {
		t.Errorf("replay %+v", again)
	}
	// Another file, or another name for it, is a conflict that saves nothing.
	wantRefusal(t, m.addShown("author", before, "other.pdf", filesPDF, `{"title":"Other","after":"plan"}`), 409, "artifact_version_conflict")
	wantRefusal(t, m.addShown("editor", before, `C:\Moje\Nabi`+"\u0301"+`dka?.pdf`, filesPDF+"n", `{"title":"Another","after":"plan"}`), 409, "artifact_version_conflict")
	wantRefusal(t, m.addShown("author", before-1, "other.pdf", filesPDF, `{"title":"Other","after":"plan"}`), 409, "artifact_version_conflict")

	// A name that is taken gets a number and nothing is replaced; a drawing gets its own block.
	m.invite("jana@example.com", "")
	second := shownReceipt(t, m.addShown("author", m.latest(), "NABÍDKA-.PDF", filesPDF+"2", `{"title":"Second"}`))
	if second.Path != "docs/NABÍDKA--2.PDF" || !second.HasClients {
		t.Errorf("second %+v", second)
	}
	drawing := shownReceipt(t, m.addShown("author", m.latest(), "Pudorys.dxf", "0\nSECTION\n", `{"title":"Ground plan","after":"file"}`))
	if app := m.appSource("author", drawing.Version); drawing.Path != "drawings/Pudorys.dxf" || !strings.Contains(app, `{"id":"drawing","type":"drawing","title":"Ground plan"`) {
		t.Errorf("drawing %+v: %s", drawing, app)
	}
	if n := len(filesOf(t, m.do("author", "GET", artifactFilesURL, "")).Files); n != 6 {
		t.Errorf("%d attached files, want 6", n)
	}
}

func TestAddedFileNeedsAPersonWhoMayEdit(t *testing.T) {
	m := newClientMatrix(t)
	const show = `{"title":"Offer","after":"plan"}`
	head := m.latest()
	may := map[string]bool{"author": true, "editor": true}
	for _, private := range []bool{false, true} {
		if private {
			mustExec(t, m.f.db, `UPDATE pages SET private_audience=1 WHERE id=?`, m.page)
			may = map[string]bool{"author": true}
		}
		for _, user := range []string{"reader", "commenter", "member", "guest", "guestadmin", "wsadmin", "wsowner", "editor", "author"} {
			base := m.latest()
			rr := m.addShown(user, base, "offer.pdf", filesPDF+user, show)
			switch {
			case may[user]:
				shownReceipt(t, rr)
			case rr.Code != 403 && rr.Code != 404:
				t.Errorf("%s private=%t: %d %s", user, private, rr.Code, rr.Body)
			case m.latest() != base:
				t.Errorf("%s private=%t made a version", user, private)
			}
			// Without the right nobody learns what the App holds, whatever they ask.
			if other := m.addShown(user, base, "offer.pdf", filesPDF, `{"title":"Offer","after":"no-such-block"}`); !may[user] && (other.Code != rr.Code || other.Body.String() != rr.Body.String()) {
				t.Errorf("%s private=%t: %s, for a missing block %s", user, private, rr.Body, other.Body)
			}
		}
	}
	if m.latest() != head+3 {
		t.Errorf("%d versions made, want 3", m.latest()-head)
	}
	// Only an upload places a file; a copy from a crew, which agents make, does not.
	body := strings.TrimSuffix(filesAddBody(int(m.latest()), "fcrew", "docs/x.pdf", "shared/plan.pdf"), "}") + `,"show":` + show + `}`
	if rr := m.do("author", "POST", artifactFilesURL, body); rr.Code != 400 {
		t.Errorf("show in a copy: %d %s", rr.Code, rr.Body)
	}
}

func TestAddedFileRefusals(t *testing.T) {
	m := newClientMatrix(t)
	head := m.latest()
	for name, c := range map[string]struct {
		file, content, show string
		status              int
		code                string
	}{
		"no name":               {"a.pdf", filesPDF, `{"title":" "}`, 400, "file_title"},
		"a long name":           {"a.pdf", filesPDF, `{"title":"` + strings.Repeat("x", 121) + `"}`, 400, "file_title"},
		"a name nobody can see": {"a.pdf", filesPDF, `{"title":"a\u202eb"}`, 400, "app_invalid"},
		"no such block":         {"a.pdf", filesPDF, `{"title":"A","after":"gone"}`, 409, "app_no_place"},
		"not a PDF":             {"a.pdf", "text", `{"title":"A"}`, 422, "file_type"},
		"a picture":             {"a.jpg", "\xff\xd8\xff\xe0" + strings.Repeat("j", 600), `{"title":"A"}`, 422, "photo_damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefusal(t, m.addShown("author", head, c.file, c.content, c.show), c.status, c.code)
		})
	}
	if m.latest() != head {
		t.Fatal("a refused file made a version")
	}
	// A full App says so, and the file is not kept.
	var blocks []string
	for i := range 60 {
		blocks = append(blocks, fmt.Sprintf(`{"id":"h%d","type":"heading","text":"T","level":1}`, i))
	}
	app := fmt.Sprintf(`{"schema_version":1,"title":"Full","screens":[{"id":"home","title":"Home","blocks":[%s]}]}`, strings.Join(blocks, ","))
	raw, _ := json.Marshal(map[string]any{"base_version": head, "entrypoint": "app.json", "files": []map[string]string{{"path": "app.json", "media_type": "application/json", "content": app}}})
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", string(raw), 200)
	if got := wantRefusal(t, m.addShown("author", m.latest(), "a.pdf", filesPDF, `{"title":"A","after":"h3"}`), 409, "app_blocks_full"); !strings.Contains(fmt.Sprint(got["error"]), "Nothing was saved") {
		t.Errorf("says %v", got["error"])
	}
	// Without a block that shows files it gets a screen of its own.
	if got := shownReceipt(t, m.addShown("author", m.latest(), "a.pdf", filesPDF, `{"title":"A"}`)); got.Screen != "documents" {
		t.Errorf("screen %q", got.Screen)
	}
	// A project of HTML screens has no blocks.
	plain, _ := filesMatrix(t)
	wantRefusal(t, plain.addShown("author", 3, "a.pdf", filesPDF, `{"title":"A"}`), 409, "app_required")
}

func gifWith(t *testing.T, comment string) string {
	t.Helper()
	var b bytes.Buffer
	if err := gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, 9, 7), palette.Plan9), nil); err != nil {
		t.Fatal(err)
	}
	raw := b.String()
	if comment != "" {
		raw = raw[:len(raw)-1] + "\x21\xfe" + string(rune(len(comment))) + comment + "\x00;"
	}
	return raw
}

// stored is a file of the version as readers download it, and its type.
func (m *rbacMatrix) stored(version int64, name string) (content, media string) {
	m.f.t.Helper()
	at := fmt.Sprintf("?version=%d", version)
	for _, file := range filesOf(m.f.t, m.do("author", "GET", artifactFilesURL+at, "")).Files {
		if file.Path == name {
			rr := m.do("author", "GET", artifactFilesURL+"/"+file.SHA256+at, "")
			wantCode(m.f.t, rr, 200, "read "+name)
			return rr.Body.String(), file.MediaType
		}
	}
	m.f.t.Fatalf("no %s in version %d", name, version)
	return "", ""
}

func TestAddedPicturesJoinAGalleryWithoutTheirLocation(t *testing.T) {
	m := newClientMatrix(t)
	raw := phonePhoto(t, 300, 200, 60)
	first := shownReceipt(t, m.addShown("author", m.latest(), "IMG_1.WEBP", raw, `{"title":"Beds A","after":"plan"}`))
	if first.Path != "photos/IMG_1.jpg" {
		t.Errorf("path %q", first.Path)
	}
	if kept, media := m.stored(first.Version, first.Path); strings.Contains(kept, "GPS") || media != "image/jpeg" {
		t.Errorf("the picture was kept as it was sent, as %s", media)
	}
	if app, want := m.appSource("author", first.Version), `{"id":"gallery","type":"gallery","images":[{"file":"photos/IMG_1.jpg","alt":"Beds A"}]}`; !strings.Contains(app, want) {
		t.Fatalf("app.json: %s", app)
	}
	// The next one joins it, whatever a phone calls it.
	second := shownReceipt(t, m.addShown("author", m.latest(), "IMG_1", raw, `{"title":"Pond","after":"gallery"}`))
	if app := m.appSource("author", second.Version); second.Path != "photos/IMG_1-2.jpg" || strings.Count(app, `"type":"gallery"`) != 1 || !strings.Contains(app, ",\n"+`{"file":"photos/IMG_1-2.jpg","alt":"Pond"}]`) {
		t.Errorf("%+v: %s", second, app)
	}
	if again := shownReceipt(t, m.addShown("author", second.Version-1, "IMG_1", raw, `{"title":"Pond","after":"gallery"}`)); !again.Replayed || again.Version != second.Version {
		t.Errorf("replay %+v", again)
	}
	plain := gifWith(t, "")
	moving := shownReceipt(t, m.addShown("author", m.latest(), "a.gif", plain, `{"title":"Moves"}`))
	if got, media := m.stored(moving.Version, "photos/a.gif"); got != plain || media != "image/gif" {
		t.Errorf("GIF kept as %s", media)
	}
	head := m.latest()
	wantRefusal(t, m.addShown("author", head, "b.gif", gifWith(t, "50.08 N"), `{"title":"A"}`), 422, "photo_type")
	wantRefusal(t, m.addShown("author", head, "b.heic", "\x00\x00\x00\x18ftypheic"+strings.Repeat("h", 600), `{"title":"A"}`), 422, "photo_heic")
	wantRefusal(t, m.addShown("author", head, "b.tif", "II*\x00"+strings.Repeat("t", 600), `{"title":"A"}`), 422, "photo_type")

	// Replacing cleans too, and a picture may take the place of one of another type.
	wantCode(t, m.uploadPairs("author", int(head), "photos/a.gif", raw), 200, "replace")
	if got, media := m.stored(head+1, "photos/a.gif"); strings.Contains(got, "GPS") || media != "image/jpeg" {
		t.Errorf("a replaced picture is %s", media)
	}

	// Others have every place for cleaning.
	var places []*photo.Place
	for {
		place, err := photo.Begin()
		if err != nil {
			break
		}
		places = append(places, place)
	}
	busy := m.addShown("author", m.latest(), "c.jpg", raw, `{"title":"A"}`)
	for _, place := range places {
		place.End()
	}
	if wantRefusal(t, busy, 503, "photo_busy"); busy.Header().Get("Retry-After") == "" || m.latest() != head+1 {
		t.Error("a busy server saved something or does not say when to come back")
	}
	if left, _ := filepath.Glob(filepath.Join(m.f.r.pages.storagePath, "attachments", "*", ".tmp-*")); len(left) > 0 {
		t.Errorf("staged files stayed: %v", left)
	}
}

func TestAddedModelIsDrawnOrKeptAsAFile(t *testing.T) {
	m := newClientMatrix(t)
	add := func(name, content, title string) *httptest.ResponseRecorder {
		return m.addShown("editor", m.latest(), name, content, fmt.Sprintf(`{"title":%q,"after":"plan"}`, title))
	}
	stored := func(name string) string {
		for _, file := range filesOf(t, m.do("author", "GET", artifactFilesURL, "")).Files {
			if file.Path == name {
				return file.MediaType
			}
		}
		return "missing"
	}
	got := shownReceipt(t, add("Lavička.glb", modelGLB(""), "Bench"))
	if app := m.appSource("author", got.Version); got.ModelProblem != "" || got.Path != "models/Lavička.glb" || stored(got.Path) != "model/gltf-binary" || !strings.Contains(app, `{"id":"model","type":"model","title":"Bench","file":"models/Lavička.glb"}`) {
		t.Fatalf("model %+v, stored as %s: %s", got, stored(got.Path), app)
	}
	// It cannot be drawn: the App still has it, as a file, and says why.
	linked, base := modelGLB(`,"uri":"https://evil.example/a.bin"`), m.latest()
	got = shownReceipt(t, add("linked.GLB", linked, "Shed"))
	if app := m.appSource("author", got.Version); got.ModelProblem != "linked" || stored(got.Path) != "application/octet-stream" || !strings.Contains(app, `{"id":"file","type":"file","title":"Shed","file":"models/linked.GLB"}`) {
		t.Fatalf("linked %+v, stored as %s: %s", got, stored(got.Path), app)
	}
	if again := shownReceipt(t, m.addShown("editor", base, "linked.GLB", linked, `{"title":"Shed","after":"plan"}`)); !again.Replayed || again.Version != got.Version || again.ModelProblem != "linked" {
		t.Errorf("replay %+v", again)
	}
	// Nothing opens a damaged one, so it is not kept.
	before := m.latest()
	wantRefusal(t, add("page.glb", "<script>1</script>", "Page"), 422, "model_refused")
	if m.latest() != before {
		t.Error("a damaged model was saved")
	}
	// A picture under this name is a picture.
	if got = shownReceipt(t, add("photo.glb", phonePhoto(t, 300, 200, 60), "Photo")); got.ModelProblem != "" || got.Path != "photos/photo.jpg" {
		t.Errorf("picture %+v", got)
	}
}
