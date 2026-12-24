package api

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/photo"
)

const gifWithComment = "GIF89a\x01\x00\x01\x00\x00\x00\x00!\xfe\x05hello\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x01D\x00;"

type pictureRig struct {
	*clientMatrix
	t *testing.T
}

// newPictureRig shares a version whose files include pictures with a place.
func newPictureRig(t *testing.T) *pictureRig {
	t.Helper()
	m := newClientMatrix(t)
	place := phonePhoto(t, 90, 60, 10)
	brief, err := os.ReadFile("../craftagent/wordcraft/testdata/project-brief.docx")
	if err != nil {
		t.Fatal(err)
	}
	sheet, err := os.ReadFile("testdata/craft-chart-add/chart.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	src := map[string]string{
		"brief.docx": string(brief), "sheet.xlsx": string(sheet), "new.jxl": "\xff\x0a\xfa\x7f",
		"visit.docx": zipWith(t, "[Content_Types].xml", "<Types/>", "word/media/image1.jpeg", place), "photos.zip": zipWith(t, "a.txt", "a", "a.jpg", place),
		"walk.mp4": "\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  \x00\x00\x00\x20moov+50.0755+014.4378/",
		"clip.bin": "\x00\x00\x00\x20ftypisom\x00\x00\x02\x00", "report.pdf": pdfWithPhoto(place), "text.pdf": pdfWithPhoto(""), "house.glb": modelGLB(""),
		"garden.jpg": phonePhoto(t, 900, 600, 10), "view.webp": phonePhoto(t, 300, 200, 90),
		"plain.gif": strings.Replace(gifWithComment, "!\xfe\x05hello\x00", "", 1), "note.gif": gifWithComment,
		"scan.pdf": phonePhoto(t, 200, 100, 40),
	}
	add := []string{}
	stub := &artifactSourceStub{files: map[string]string{}}
	for name, body := range src {
		stub.files["fcrew:shared/"+name] = body
		add = append(add, name, "shared/"+name)
	}
	m.f.r.pages.crewFiles = stub.open
	m.must("author", "POST", artifactFilesURL, filesAddBody(int(m.latest()), "fcrew", add...), 200)
	m.shareApp("Style")
	return &pictureRig{m, t}
}

func zipWith(t *testing.T, entries ...string) string {
	t.Helper()
	var out strings.Builder
	w := zip.NewWriter(&out)
	for i := 0; i+1 < len(entries); i += 2 {
		f, err := w.Create(entries[i])
		if err == nil {
			_, err = io.WriteString(f, entries[i+1])
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// pdfWithPhoto is a PDF of one text and one photo, unless that is empty.
func pdfWithPhoto(photo string) string {
	out := "%PDF-1.4\n4 0 obj\n<</Length 20>>\nstream\nBT (GPSLatitude) Tj ET\nendstream\nendobj\n"
	if photo != "" {
		out += fmt.Sprintf("5 0 obj\n<</Subtype/Image/Filter/DCTDecode/Length %d>>\nstream\n%s\nendstream\nendobj\n", len(photo), photo)
	}
	return out + "trailer\n<</Root 1 0 R>>\n%%EOF\n"
}

func (g *pictureRig) approveFiles(user, more string, files ...string) *httptest.ResponseRecorder {
	names, _ := json.Marshal(files)
	return g.do(user, "PUT", releasePath, fmt.Sprintf(`{"base_release":%d,"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":%s%s}`, g.count(`SELECT release FROM artifact_client_releases WHERE page_id=?`, g.page), g.shared, names, more))
}

func (g *pictureRig) stops(rr *httptest.ResponseRecorder, want string) {
	g.t.Helper()
	var body struct {
		Code     string
		Pictures []clientPicture
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	got := ""
	for _, p := range body.Pictures {
		got += fmt.Sprintf("%s:%v ", p.Path, p.CanClean)
		if p.CanAccept {
			got = strings.TrimSuffix(got, "false ") + "accept "
		}
		if (p.Message == "") != p.CanClean || p.CanClean && p.CanAccept {
			g.t.Errorf("%+v", p)
		}
	}
	if rr.Code != 409 || body.Code != "client_pictures_location" || strings.TrimSpace(got) != want {
		g.t.Errorf("%d %s, want %s", rr.Code, rr.Body, want)
	}
}

func (g *pictureRig) digest(version int64, path string) (sha string) {
	g.t.Helper()
	if err := g.f.db.QueryRow(`SELECT sha256 FROM artifact_version_files WHERE page_id=? AND version=? AND path=?`, g.page, version, path).Scan(&sha); err != nil {
		g.t.Fatal(path, version, err)
	}
	return sha
}

func TestClientReleaseStopsAtPicturesWithALocation(t *testing.T) {
	g := newPictureRig(t)
	before, versions := g.shared, g.count(`SELECT count(*) FROM artifact_versions WHERE page_id=?`, g.page)
	audits := func() int {
		return g.count(`SELECT count(*) FROM audit_logs WHERE action='artifact.project_shared'`) + g.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientRelease)
	}
	audited := audits()

	// By content and not by name; what was not chosen does not matter.
	g.stops(g.approveFiles("author", "", "garden.jpg", "note.gif", "plain.gif", "plan.pdf", "scan.pdf", "view.webp"), "garden.jpg:true note.gif:false scan.pdf:true view.webp:true")
	// A GIF can't be cleaned, so nothing is.
	g.stops(g.approveFiles("author", `,"remove_location":true`, "garden.jpg", "note.gif"), "garden.jpg:true note.gif:false")
	if g.do("editor", "PUT", releasePath, `{}`).Code < 400 || g.approveFiles("editor", `,"remove_location":true`, "garden.jpg").Code != 403 {
		t.Error("an editor approves")
	}
	if n := g.count(`SELECT count(*) FROM artifact_versions WHERE page_id=?`, g.page); n != versions || audits() != audited || g.count(`SELECT release FROM artifact_client_releases WHERE page_id=?`, g.page) != 1 {
		t.Fatal("a refused approval changed something")
	}

	rr := g.approveFiles("author", `,"remove_location":true`, "garden.jpg", "plain.gif", "plan.pdf", "view.webp")
	var out clientReleaseResponse
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || out.Current.Release != 2 || out.Current.Version != before+1 || out.Shared.Version != before+1 || len(out.Current.Files) != 4 {
		t.Fatalf("cleaned: %d %s", rr.Code, rr.Body)
	}
	if audits() != audited+2 {
		t.Errorf("%d audit entries", audits()-audited)
	}
	c := g.invite("jana@example.com", "").signIn()
	var app clientAppResponse
	if err := json.Unmarshal(c.do("GET", "/app", "").Body.Bytes(), &app); err != nil {
		t.Fatal(err)
	}
	for _, file := range app.Attachments {
		body := c.do("GET", "/files/"+file.SHA256, "").Body.Bytes()
		if found, _ := photo.Location(t.Context(), body); found || len(body) == 0 {
			t.Errorf("%s for the client: %d bytes, location %v", file.Path, len(body), found)
		}
		cleaned := file.Path == "garden.jpg" || file.Path == "view.webp"
		if cleaned && (file.MediaType != "image/jpeg" || !file.Inline) {
			t.Errorf("%s: %+v", file.Path, file)
		}
		old := g.digest(before, file.Path)
		if (old != file.SHA256) != cleaned {
			t.Errorf("%s: from %s to %s", file.Path, old, file.SHA256)
		}
		if cleaned {
			// The version before keeps its original, out of the client's reach.
			c.want(c.do("GET", "/files/"+old, ""), 404, "client_not_found")
			if rr := g.do("author", "GET", fmt.Sprintf("/api/v1/pages/matrix/artifact/files/%s?version=%d", old, before), ""); rr.Code != 200 {
				t.Errorf("original of %s: %d", file.Path, rr.Code)
			}
		}
	}
	// A picture nobody chose is carried over as it was.
	if g.digest(before, "scan.pdf") != g.digest(before+1, "scan.pdf") {
		t.Error("a file that was not chosen changed")
	}
	// Nothing is left to remove, so the same request makes no other version.
	g.shared = before + 1
	if rr := g.approveFiles("author", `,"remove_location":true`, "garden.jpg", "view.webp"); rr.Code != 200 || g.latest() != before+1 {
		t.Errorf("again: %d %s, version %d", rr.Code, rr.Body, g.latest())
	}
}

// A video, and a PDF or 3D model with a picture that has a place, goes to
// clients only when the owner names it.
func TestClientReleaseAsksAboutWhatItCannotClean(t *testing.T) {
	g := newPictureRig(t)
	all := []string{"brief.docx", "clip.bin", "garden.jpg", "house.glb", "new.jxl", "note.gif", "photos.zip", "plan.pdf", "report.pdf", "sheet.xlsx", "text.pdf", "visit.docx", "walk.mp4"}
	const stopped = "clip.bin:accept garden.jpg:true new.jxl:false note.gif:false photos.zip:accept report.pdf:accept visit.docx:accept walk.mp4:accept"
	g.stops(g.approveFiles("author", "", all...), stopped)
	// Agreeing to clean copies says nothing about a video.
	g.stops(g.approveFiles("author", `,"remove_location":true`, "garden.jpg", "walk.mp4"), "garden.jpg:true walk.mp4:accept")
	// What can be cleaned or replaced has no way around that.
	g.stops(g.approveFiles("author", `,"accept_location":["garden.jpg","new.jxl","note.gif","walk.mp4"]`, "garden.jpg", "new.jxl", "note.gif", "walk.mp4"), "garden.jpg:true new.jxl:false note.gif:false")

	if rr := g.approveFiles("author", "", "brief.docx", "house.glb", "plan.pdf", "sheet.xlsx", "text.pdf"); rr.Code != 200 {
		t.Fatalf("files without a picture: %d %s", rr.Code, rr.Body)
	}
	if rr := g.approveFiles("author", `,"remove_location":true,"accept_location":["walk.mp4","report.pdf","text.pdf","other.mp4"]`, "garden.jpg", "report.pdf", "text.pdf", "walk.mp4"); rr.Code != 200 {
		t.Fatalf("confirmed: %d %s", rr.Code, rr.Body)
	}
	var audited, noted string
	if err := g.f.db.QueryRow(`SELECT metadata FROM audit_logs WHERE action=? ORDER BY created_at DESC,rowid DESC LIMIT 1`, auditActionClientRelease).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if err := g.f.db.QueryRow(`SELECT payload FROM journal_entries WHERE entry_type=? ORDER BY ts DESC,rowid DESC LIMIT 1`, string(journalArtifactClientAccess)).Scan(&noted); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(audited, `"location_accepted":["report.pdf","walk.mp4"]`) || !strings.Contains(noted, `"location_accepted":2`) || strings.Contains(noted, "walk") {
		t.Errorf("audit %s, journal %s", audited, noted)
	}
}

// Every member reads the journal, so the names of what clients see are only in
// the audit log.
func TestJournalCountsWhatClientsSee(t *testing.T) {
	m := newClientMatrix(t)
	var audited, noted string
	if err := m.f.db.QueryRow(`SELECT a.metadata,j.payload FROM audit_logs a,journal_entries j WHERE a.action=? AND j.entry_type=?`, auditActionClientRelease, string(journalArtifactClientAccess)).Scan(&audited, &noted); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sales", "amount", "wishes"} {
		if !strings.Contains(audited, name) || strings.Contains(noted, name) {
			t.Errorf("%s: audit %s, journal %s", name, audited, noted)
		}
	}
	if !strings.Contains(noted, `"collections":1`) || !strings.Contains(noted, `"forms":1`) || !strings.Contains(noted, `"files":1`) {
		t.Errorf("journal %s", noted)
	}
}

func TestCleaningForClientsKeepsUnsharedWork(t *testing.T) {
	g := newPictureRig(t)
	g.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", clientApp(g.latest(), "Draft"), 200)
	latest := g.latest()
	files := func() (n int) {
		_ = filepath.WalkDir(g.f.r.pages.storagePath, func(_ string, d os.DirEntry, _ error) error {
			if !d.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	stored := files()
	rr := g.approveFiles("author", `,"remove_location":true`, "garden.jpg")
	if rr.Code != 409 || !strings.Contains(rr.Body.String(), "client_newer_version") {
		t.Errorf("%d %s", rr.Code, rr.Body)
	}
	if g.latest() != latest || g.count(`SELECT shared_version FROM artifact_version_heads WHERE page_id=?`, g.page) != int(g.shared) || files() != stored {
		t.Errorf("something stayed: version %d, %d files of %d", g.latest(), files(), stored)
	}
	// Without a location to remove, the draft is in nobody's way.
	if rr := g.approveFiles("author", `,"remove_location":true`, "plain.gif"); rr.Code != 200 {
		t.Errorf("no location: %d %s", rr.Code, rr.Body)
	}
}

func TestClientReleaseNeedsTheBytesOfItsFiles(t *testing.T) {
	g := newPictureRig(t)
	name, err := attachmentBlobPath(g.f.r.pages.storagePath, rbacWS, g.digest(g.shared, "garden.jpg"))
	if err == nil {
		err = os.Remove(name)
	}
	if err != nil {
		t.Fatal(err)
	}
	if rr := g.approveFiles("author", "", "garden.jpg"); rr.Code != 409 || !strings.Contains(rr.Body.String(), "artifact_file_missing") {
		t.Errorf("%d %s", rr.Code, rr.Body)
	}
}
