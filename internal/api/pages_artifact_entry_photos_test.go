package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/photo"
)

// phonePhoto is a JPEG that carries a location in its EXIF and in a comment.
func phonePhoto(t *testing.T, w, h int, shade uint8) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = shade, uint8(i/4%w), 90, 255
	}
	img.Set(0, 0, color.White)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	comment := "GPS 50.0875 N 14.4213 E"
	segment := append([]byte{0xff, 0xfe, 0, byte(len(comment) + 2)}, comment...)
	return string(b.Bytes()[:2]) + string(segment) + string(b.Bytes()[2:])
}

type entryPhotosRig struct {
	*pageContentRig
	src  *artifactSourceStub
	root string
}

func newEntryPhotosRig(t *testing.T) *entryPhotosRig {
	t.Helper()
	g := &entryPhotosRig{pageContentRig: newPageContentRig(t), src: &artifactSourceStub{files: map[string]string{}}, root: t.TempDir()}
	plentyOfDisk(t)
	g.router.pages.crewFiles, g.router.pages.storagePath = g.src.open, g.root
	mustExec(t, g.f.rig.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('photos-member',?,?,'MEMBER')`, g.f.a.CrewID, g.f.a.HumanUserID)
	g.publish(t, 1, strings.Replace(diaryApp, `"type":"cards"`, `"type":"cards","photos":true`, 1))
	g.client(t)
	crew := g.f.a.CrewID + ":shared/"
	g.src.files[crew+"beds.jpg"] = phonePhoto(t, 900, 600, 10)
	g.src.files[crew+"pond.jpg"] = phonePhoto(t, 300, 200, 200)
	g.src.files[crew+"torn.jpg"] = phonePhoto(t, 300, 200, 60)[:900]
	g.src.files["foreign:shared/x.jpg"] = phonePhoto(t, 300, 200, 1)
	return g
}

// client gives the App somebody outside the workspace with a link that works.
func (g *entryPhotosRig) client(t *testing.T) {
	t.Helper()
	db, ws, owner := g.f.rig.db, g.f.a.WorkspaceID, g.f.a.HumanUserID
	const at = "2026-12-22T10:00:00.000Z"
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'photo-clients',id,?,1 FROM feature_flags WHERE key='artifact_client_links'`, ws)
	mustExec(t, db, `UPDATE pages SET private_audience=0 WHERE id=?`, g.page)
	mustExec(t, db, `INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at) VALUES(?,?,1,1,'{}','[]','[]',?,?)`, g.page, ws, owner, at)
	mustExec(t, db, `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,token_hash,ttl_days,expires_at,issued_by_user_id,created_at,link_issued_at) VALUES('photo-client',?,?,'Jana','jana@example.com','x',30,'2099-01-01T00:00:00.000Z',?,?,?)`, ws, g.page, owner, at, at)
}

const bedsAndPond = `[{"path":"/crew/shared/beds.jpg","alt":" New beds "},{"path":"/crew/shared/pond.jpg","alt":"The pond"}]`

func (g *entryPhotosRig) add(date, title string, version int, photos string) *httptest.ResponseRecorder {
	if photos != "" {
		photos = `,"photos":` + photos
	}
	return g.tool(artifactEntryAdd, "garden", fmt.Sprintf(`{"collection":"diary","date":%q,"values":{"title":%q},"version":%d%s}`, date, title, version, photos))
}

type entryDocument struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
	artifactEntryPhotos
}

func (g *entryPhotosRig) request(user, method, path, body string, session bool) *httptest.ResponseRecorder {
	p := g.router.pages
	handler := p.GetArtifactData
	switch {
	case strings.HasPrefix(path, "proposals?"):
		handler = p.ListArtifactProposals
	case strings.HasPrefix(path, "proposals/") && strings.Contains(path, "/photos/"):
		handler = p.GetArtifactProposalPhoto
	case strings.HasPrefix(path, "proposals/"):
		handler = p.DecideArtifactProposal
	case strings.HasSuffix(path, "/photos/show"):
		handler = p.ShowArtifactEntry
	case strings.Contains(path, "/photos/"):
		handler = p.GetArtifactEntryPhoto
	case strings.HasPrefix(path, "files/"):
		handler = p.GetArtifactFile
	case method == "DELETE":
		handler = p.DeleteArtifactDataRow
	}
	return g.person(user, method, "/api/v1/pages/garden/artifact/"+path, body, session, handler)
}

func (g *entryPhotosRig) read(t *testing.T, user string) (docs map[string]entryDocument, canShow bool) {
	t.Helper()
	w := g.request(user, "GET", "data/diary?version=2", "", true)
	var out struct {
		Documents     []entryDocument `json:"documents"`
		CanShowPhotos bool            `json:"can_show_photos"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	docs = map[string]entryDocument{}
	for _, d := range out.Documents {
		docs[d.ID] = d
	}
	return docs, out.CanShowPhotos
}

func (g *entryPhotosRig) proposals(t *testing.T, user string) artifactProposalsResponse {
	t.Helper()
	var out artifactProposalsResponse
	if w := g.request(user, "GET", "proposals?version=2", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("proposals: %d %s", w.Code, w.Body)
	}
	return out
}

func (g *entryPhotosRig) decide(user, id, decision string, session bool) *httptest.ResponseRecorder {
	return g.request(user, "POST", "proposals/"+id, fmt.Sprintf(`{"decision":%q}`, decision), session)
}

// showAll shows clients everything that waits, one thing after another.
func (g *entryPhotosRig) showAll(t *testing.T) {
	t.Helper()
	for _, p := range g.proposals(t, g.f.a.HumanUserID).Proposals {
		if w := g.decide(g.f.a.HumanUserID, p.ID, "show", true); w.Code != 200 {
			t.Fatalf("show %s of %s: %d %s", p.Kind, p.Document, w.Code, w.Body)
		}
	}
}

func (g *entryPhotosRig) version(t *testing.T, day string) int {
	t.Helper()
	return g.count(t, `SELECT version FROM artifact_data_documents WHERE id=?`, day)
}

// stored are the digests on disk; temporary files count too.
func (g *entryPhotosRig) stored(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(g.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		out[d.Name()] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *entryPhotosRig) nothingSaved(t *testing.T) {
	t.Helper()
	if n := g.count(t, `SELECT (SELECT count(*) FROM artifact_data_documents)+(SELECT count(*) FROM artifact_entry_photos)+(SELECT count(*) FROM artifact_file_blobs)`); n != 0 {
		t.Errorf("%d rows were saved", n)
	}
	if files := g.stored(t); len(files) != 0 {
		t.Errorf("%d files were left behind", len(files))
	}
}

func TestArtifactEntryPhotosFromCrewToShow(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	owner := g.f.a.HumanUserID
	const day = "2026-12-22"
	out := contentReply(t, g.add(day, "Beds", 0, bedsAndPond), 200)
	if next := fmt.Sprint(out["next"]); out["state"] != "added" || !strings.Contains(next, "2 photos") || !strings.Contains(next, "Waiting for you") || strings.Contains(next, "the text") {
		t.Fatalf("added: %v", out)
	}
	// The team has the text; of the photos the App's data says nothing.
	docs, canShow := g.read(t, owner)
	if d := docs[day]; !canShow || len(d.Photos) != 0 || d.PhotosShown != nil {
		t.Fatalf("read: %v %+v", canShow, d)
	}
	waiting := g.proposals(t, owner)
	if !waiting.CanDecide || len(waiting.Proposals) != 2 {
		t.Fatalf("waiting: %+v", waiting)
	}
	first, second := waiting.Proposals[0], waiting.Proposals[1]
	if first.Kind != "photo" || first.Document != day || first.Value != nil || first.Photo.Alt != "New beds" || first.Photo.MediaType != "image/jpeg" || first.CanAccept || !first.CanShow {
		t.Fatalf("first: %+v", first)
	}
	beds, pond := *first.Photo, *second.Photo
	if beds.Large.Width != 900 || beds.Large.Height != 600 || beds.Small.Width != 640 || pond.Large != pond.Small {
		t.Fatalf("copies: %+v %+v", beds, pond)
	}
	// Nothing of the source is kept: not the file, not its location.
	files := g.stored(t)
	if len(files) != 3 {
		t.Fatalf("%d files, want 3", len(files))
	}
	for name, b := range files {
		if bytes.Contains(b, []byte("GPS")) || bytes.Contains(b, []byte("Exif")) {
			t.Errorf("%s still says where it was taken", name)
		}
	}
	if n := g.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, g.page); n != 2 {
		t.Errorf("%d versions of the App", n)
	}

	// Only the owner, signed in.
	if out := contentReply(t, g.decide(owner, first.ID, "show", false), 403); out["code"] != "content_needs_session" {
		t.Errorf("a token: %v", out)
	}
	if w := g.decide(g.f.rig.adminID, first.ID, "show", true); w.Code/100 != 4 {
		t.Errorf("an administrator: %d", w.Code)
	}
	if w := g.decide(owner, first.ID, "everything", true); w.Code != 400 {
		t.Errorf("an unknown decision: %d", w.Code)
	}
	if n := len(g.proposals(t, owner).Proposals); n != 2 {
		t.Fatalf("%d wait after refusals", n)
	}

	// One photo is shown; the other waits on, and nobody learns of it there.
	if w := g.decide(owner, first.ID, "show", true); w.Code != 200 {
		t.Fatalf("show: %d %s", w.Code, w.Body)
	}
	docs, _ = g.read(t, owner)
	d := docs[day]
	if len(d.Photos) != 1 || d.Photos[0] != beds || d.PhotosShown == nil || !*d.PhotosShown {
		t.Fatalf("after one: %+v", d)
	}
	if w := g.decide(owner, first.ID, "show", true); w.Code != 404 {
		t.Errorf("decided twice: %d", w.Code)
	}

	// The bytes, for who may read the row, in this row only.
	at := func(day, sha string) string { return "data/diary/" + day + "/photos/" + sha + "?version=2" }
	if w := g.request(owner, "GET", at(day, beds.Small.SHA256), "", true); w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(w.Body.Bytes(), files[beds.Small.SHA256]) {
		t.Fatalf("photo: %d %v", w.Code, w.Header())
	}
	mustExec(t, g.f.rig.db, `INSERT INTO users(id,email) VALUES('stranger','stranger@example.test')`)
	mustExec(t, g.f.rig.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('stranger-m',?,'stranger','MEMBER')`, g.f.a.WorkspaceID)
	for name, c := range map[string][3]string{
		"without a version":   {owner, strings.TrimSuffix(at(day, beds.Large.SHA256), "?version=2"), "400"},
		"of another row":      {owner, at("2026-12-21", beds.Large.SHA256), "404"},
		"unknown":             {owner, at(day, strings.Repeat("0", 64)), "404"},
		"that waits":          {owner, at(day, pond.Large.SHA256), "404"},
		"as an attached file": {owner, "files/" + pond.Large.SHA256, "404"},
		"by somebody else":    {"stranger", at(day, beds.Large.SHA256), "404"},
	} {
		w := g.request(c[0], "GET", c[1], "", true)
		if fmt.Sprint(w.Code) != c[2] {
			t.Errorf("%s: %d, want %s: %.200s", name, w.Code, c[2], w.Body)
		}
	}

	// Other words of the agent for an entry the owner has decided about wait
	// too, and clients go on seeing what they saw.
	at2 := g.version(t, day)
	if out := contentReply(t, g.add(day, "Beds and pond", at2, ""), 200); !strings.Contains(fmt.Sprint(out["next"]), "the text and 1 photo") {
		t.Errorf("other words: %v", out)
	}
	if docs, _ = g.read(t, owner); docs[day].Version != int64(at2) || !*docs[day].PhotosShown {
		t.Errorf("the entry changed before the owner looked: %+v", docs[day])
	}
	if out := contentReply(t, g.add(day, "Beds and pond", 0, `[]`), 409); out["code"] != "entry_exists" || out["photos"] != 2.0 {
		t.Errorf("exists: %v", out)
	}
	g.showAll(t)
	docs, _ = g.read(t, owner)
	if d = docs[day]; len(d.Photos) != 2 || !*d.PhotosShown || g.count(t, `SELECT count(*) FROM artifact_data_documents WHERE json_extract(value_json,'$.title')='Beds and pond'`) != 1 {
		t.Fatalf("all shown: %+v", d)
	}
	if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action=?`, auditActionArtifactEntryShown); n != 3 {
		t.Errorf("%d audit entries", n)
	}
	// Only a person takes away a photo the team has, and the same again is no
	// second change.
	if out := contentReply(t, g.add(day, "Beds and pond", 0, `[{"path":"/crew/shared/pond.jpg","alt":"The pond"}]`), 200); out["state"] != "unchanged" || out["next"] != nil && out["next"] != "" {
		t.Errorf("repeated: %v", out)
	}
	if docs, _ = g.read(t, owner); len(docs[day].Photos) != 2 {
		t.Errorf("the agent took a photo away: %+v", docs[day])
	}
	contentReply(t, g.add("2026-12-21", "No photos", 0, `[]`), 200)
	if w := g.request(owner, "POST", "data/diary/2026-12-21/photos/show", `{"version":1}`, true); w.Code != 404 {
		t.Errorf("a row that never had photos: %d", w.Code)
	}
}

func TestArtifactEntryPhotosAreAllOrNothing(t *testing.T) {
	g := newEntryPhotosRig(t)
	// Without permission no file is even opened.
	if w := g.add("2026-12-22", "Beds", 0, bedsAndPond); w.Code/100 != 4 || len(g.src.opened) != 0 {
		t.Fatalf("without permission: %d, opened %v", w.Code, g.src.opened)
	}
	g.allow(t)
	eleven := "[" + strings.TrimSuffix(strings.Repeat(`{"path":"/crew/shared/beds.jpg","alt":"x"},`, 11), ",") + "]"
	for name, c := range map[string]struct {
		photos, code string
		status       int
	}{
		"a torn one among good ones": {`[{"path":"/crew/shared/beds.jpg","alt":"a"},{"path":"/crew/shared/torn.jpg","alt":"b"}]`, photo.CodeDamaged, 422},
		"a missing one":              {`[{"path":"/crew/shared/beds.jpg","alt":"a"},{"path":"/crew/shared/none.jpg","alt":"b"}]`, "", 404},
		"a path that leaves":         {`[{"path":"/crew/shared/../../foreign/shared/x.jpg","alt":"a"}]`, "", 0},
		"another agent's output":     {`[{"path":"/output/somebody/x.jpg","alt":"a"}]`, "", 0},
		"a file of the server":       {`[{"path":"/etc/passwd","alt":"a"}]`, "", 0},
		"eleven":                     {eleven, "entry_photos", 400},
		"a long description":         {`[{"path":"/crew/shared/beds.jpg","alt":"` + strings.Repeat("a", 301) + `"}]`, "entry_photos", 400},
	} {
		w := g.add("2026-12-22", "Beds", 0, c.photos)
		if w.Code/100 != 4 || c.status != 0 && w.Code != c.status || c.code != "" && !strings.Contains(w.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		g.nothingSaved(t)
	}

	// More that wait than there are places are told to come back.
	var places []*photo.Place
	for {
		place, err := photo.Begin()
		if err != nil {
			break
		}
		places = append(places, place)
	}
	w := g.add("2026-12-22", "Beds", 0, bedsAndPond)
	for _, place := range places {
		place.End()
	}
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), photo.CodeBusy) {
		t.Errorf("busy: %d %s", w.Code, w.Body)
	}
	g.nothingSaved(t)

	// The owner takes the permission back while the photos are being prepared.
	var once sync.Once
	g.src.during = func() {
		once.Do(func() {
			if w := g.access(g.f.a.HumanUserID, "DELETE", "", true); w.Code/100 != 2 {
				t.Errorf("withdraw: %d %s", w.Code, w.Body)
			}
		})
	}
	if w := g.add("2026-12-22", "Beds", 0, bedsAndPond); w.Code/100 != 4 {
		t.Errorf("withdrawn meanwhile: %d %s", w.Code, w.Body)
	}
	g.nothingSaved(t)
}

// Two entries with one photo, written at once, share its bytes; deleting one
// leaves them to the other, and the sweep removes them after the last.
func TestArtifactEntryPhotosShareBytes(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	owner := g.f.a.HumanUserID
	const beds = `[{"path":"/crew/shared/beds.jpg","alt":"Beds"}]`
	days := []string{"2026-12-21", "2026-12-22"}
	codes := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i, day := range days {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = g.add(day, "Beds", 0, beds)
		}()
	}
	wg.Wait()
	for i, w := range codes {
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", days[i], w.Code, w.Body)
		}
	}
	g.showAll(t)
	docs, _ := g.read(t, owner)
	if len(docs) != 2 || docs[days[0]].Photos[0] != docs[days[1]].Photos[0] || len(g.stored(t)) != 2 {
		t.Fatalf("shared: %+v, %d files", docs, len(g.stored(t)))
	}
	sha := docs[days[1]].Photos[0].Large.SHA256
	remove := func(day string) {
		t.Helper()
		if w := g.request(owner, "DELETE", fmt.Sprintf("data/diary/%s?version=2&if_version=%d", day, g.version(t, day)), "", true); w.Code/100 != 2 {
			t.Fatalf("delete %s: %d %s", day, w.Code, w.Body)
		}
		for name := range g.stored(t) { // the sweep leaves young files alone
			p, old := filepath.Join(g.root, "attachments", g.f.a.WorkspaceID, name[:2], name), time.Now().Add(-48*time.Hour)
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		sweepAttachmentBlobs(t.Context(), g.f.rig.db, newTestLogger(), g.root)
	}
	remove(days[0])
	if w := g.request(owner, "GET", "data/diary/"+days[1]+"/photos/"+sha+"?version=2", "", true); w.Code != 200 {
		t.Fatalf("the other entry lost its photo: %d", w.Code)
	}
	if w := g.request(owner, "GET", "data/diary/"+days[0]+"/photos/"+sha+"?version=2", "", true); w.Code != 404 {
		t.Errorf("a deleted entry still answers: %d", w.Code)
	}
	remove(days[1])
	if files := g.stored(t); len(files) != 0 {
		t.Errorf("%d files after the last entry", len(files))
	}
}

// What clients see is what the owner has looked at: whoever else changes any
// part of the row hides it, and the owner can hide it too.
func TestArtifactEntryPhotosHideWithAChange(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	owner := g.f.a.HumanUserID
	contentReply(t, g.add("2026-12-22", "Beds", 0, bedsAndPond), 200)
	g.showAll(t)
	version := g.version(t, "2026-12-22")
	decide := func(shown, session bool, at int) *httptest.ResponseRecorder {
		return g.request(owner, "POST", "data/diary/2026-12-22/photos/show", fmt.Sprintf(`{"version":%d,"shown":%v}`, at, shown), session)
	}
	state := func(want bool) {
		t.Helper()
		docs, _ := g.read(t, owner)
		if d := docs["2026-12-22"]; int(d.Version) != version || d.PhotosShown == nil || *d.PhotosShown != want {
			t.Errorf("version %d: %+v, want shown %v", version, d, want)
		}
	}
	state(true)
	g.grant(t, g.page, "user", g.f.rig.adminID, "write")
	write := func(user string, session bool, value string) {
		t.Helper()
		body := fmt.Sprintf(`{"base_version":2,"documents":[{"id":"2026-12-22","ifVersion":%d,"value":%s}]}`, version, value)
		if w := g.person(user, "POST", "/api/v1/pages/garden/artifact/data/diary", body, session, g.router.pages.BatchArtifactData); w.Code != 200 {
			t.Fatalf("write: %d %s", w.Code, w.Body)
		}
		version++
	}
	agent := func(values, photos string) {
		t.Helper()
		// As the agent's own entry again, whoever changed it in between. What it
		// changes waits, so the entry stays as it is.
		mustExec(t, g.f.rig.db, `UPDATE artifact_data_documents SET updated_by='agent:'||?||':run'`, g.f.a.AgentID)
		out := contentReply(t, g.tool(artifactEntryAdd, "garden", fmt.Sprintf(`{"collection":"diary","date":"2026-12-22","values":%s,"version":%d%s}`, values, version, photos)), 200)
		if !strings.Contains(fmt.Sprint(out["next"]), "Not on the page yet") {
			t.Errorf("not told that it waits: %v", out)
		}
		mustExec(t, g.f.rig.db, `DELETE FROM artifact_entry_proposals`)
	}
	for _, step := range []struct {
		name   string
		change func()
		stays  bool
	}{
		{"the agent, the text", func() { agent(`{"title":"Beds","note":"Two birches"}`, "") }, true},
		{"the agent, a photo", func() { agent(`{"title":"Beds"}`, `,"photos":[{"path":"/crew/shared/pond.jpg","alt":"x"}]`) }, true},
		{"the owner", func() { write(owner, true, `{"title":"Mine","date":"2026-12-22"}`) }, true},
		{"the owner, the date", func() { write(owner, true, `{"title":"Mine","date":"2026-12-20"}`) }, true},
		{"the owner's token", func() { write(owner, false, `{"title":"Token","date":"2026-12-22"}`) }, false},
		{"somebody with Edit", func() { write(g.f.rig.adminID, true, `{"title":"Theirs","date":"2026-12-22"}`) }, false},
		{"another date by a token", func() { write(owner, false, `{"title":"Token","date":"2026-12-21"}`) }, false},
	} {
		if w := decide(true, true, version); w.Code != 200 {
			t.Fatalf("%s: show %d %s", step.name, w.Code, w.Body)
		}
		state(true)
		step.change()
		t.Log(step.name)
		state(step.stays)
	}

	// The owner takes it back, under the same rules as showing.
	if w := decide(true, true, version); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := decide(false, false, version); w.Code != 403 {
		t.Errorf("a token hides: %d", w.Code)
	}
	if w := decide(false, true, version-1); w.Code != 409 {
		t.Errorf("another version: %d", w.Code)
	}
	state(true)
	for range 2 {
		if w := decide(false, true, version); w.Code != 200 {
			t.Fatalf("hide: %d %s", w.Code, w.Body)
		}
	}
	state(false)
	if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action=? AND json_extract(metadata,'$.reason') IS NULL`, auditActionArtifactEntryHidden); n != 1 {
		t.Errorf("%d records of hiding", n)
	}
}

// An App whose cards show no photos takes none, and no file is read for it.
func TestArtifactEntryPhotosNeedACardThatShowsThem(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	targets := func() string { return g.tool(artifactContentTargets, "", `{}`).Body.String() }
	if body := targets(); !strings.Contains(body, `"photos":true`) {
		t.Errorf("targets: %s", body)
	}
	g.publish(t, 2, diaryApp)
	if body := targets(); strings.Contains(body, `"photos"`) {
		t.Errorf("targets without: %s", body)
	}
	if out := contentReply(t, g.add("2026-12-22", "Beds", 0, bedsAndPond), 409); out["code"] != "entry_photos_not_shown" || len(g.src.opened) != 0 {
		t.Errorf("%v, opened %v", out, g.src.opened)
	}
	g.nothingSaved(t)
	contentReply(t, g.add("2026-12-22", "Beds", 0, ""), 200)
}

// Whoever may change the App learns that it has a client, and nobody learns
// who. Without a client no answer speaks of what clients see.
func TestArtifactDataSaysWhetherThereAreClients(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	db, owner, editor := g.f.rig.db, g.f.a.HumanUserID, g.f.rig.adminID
	contentReply(t, g.add("2026-12-22", "Beds", 0, bedsAndPond), 200)
	g.showAll(t)
	if w := g.request(owner, "POST", "data/diary/2026-12-22/photos/show", fmt.Sprintf(`{"version":%d,"shown":false}`, g.version(t, "2026-12-22")), true); w.Code != 200 {
		t.Fatalf("hide: %d %s", w.Code, w.Body)
	}
	g.grant(t, g.page, "user", editor, "write")
	mustExec(t, db, `UPDATE pages SET private_audience=0 WHERE id=?`, g.page)
	read := func(user string) string {
		t.Helper()
		w := g.request(user, "GET", "data/diary?version=2", "", true)
		if w.Code != 200 {
			t.Fatalf("read: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	check := func(name, body string, has, shows bool) {
		t.Helper()
		if strings.Contains(body, `"has_clients":true`) != has || strings.Contains(body, `"can_show_photos":true`) != shows || strings.Contains(body, `"photos_shown"`) != has ||
			strings.Contains(body, "jana") || strings.Contains(body, "Jana") || !strings.Contains(body, `"photos"`) {
			t.Errorf("%s: %s", name, body)
		}
	}
	check("the owner", read(owner), true, true)
	check("somebody with Edit", read(editor), true, false)
	for _, gone := range []struct{ name, end, back string }{
		{"expired", `UPDATE artifact_client_recipients SET expires_at='2020-01-01T00:00:00.000Z'`, `UPDATE artifact_client_recipients SET expires_at='2099-01-01T00:00:00.000Z'`},
		{"revoked", `UPDATE artifact_client_recipients SET revoked_at='2026-12-22T10:00:00.000Z',token_hash=NULL`, `UPDATE artifact_client_recipients SET revoked_at=NULL,token_hash='x'`},
		{"switched off", `UPDATE feature_flag_overrides SET enabled=0 WHERE id='photo-clients'`, `UPDATE feature_flag_overrides SET enabled=1 WHERE id='photo-clients'`},
	} {
		mustExec(t, db, gone.end)
		check(gone.name, read(owner), false, false)
		check(gone.name+", with Edit", read(editor), false, false)
		mustExec(t, db, gone.back)
	}
	mustExec(t, db, `DELETE FROM artifact_client_recipients`)
	if w := g.upload(owner, true, phonePhoto(t, 90, 60, 3)); w.Code != 200 || strings.Contains(w.Body.String(), "photos_shown") {
		t.Errorf("a photo without clients: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT awaits_show FROM artifact_data_documents`); n != 1 {
		t.Error("the entry stopped waiting for the owner")
	}
	if out := contentReply(t, g.add("2026-12-23", "Pond", 0, bedsAndPond), 200); strings.Contains(fmt.Sprint(out["next"]), "Clients") {
		t.Errorf("the agent is told of clients: %v", out)
	}
	// A client who comes later does not see what waited.
	mustExec(t, db, `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,token_hash,ttl_days,expires_at,issued_by_user_id,created_at,link_issued_at) VALUES('later-client',?,?,'Jana','jana@example.com','y',30,'2099-01-01T00:00:00.000Z',?,?,?)`, g.f.a.WorkspaceID, g.page, owner, "2026-12-22T10:00:00.000Z", "2026-12-22T10:00:00.000Z")
	check("a client again", read(owner), true, true)
	if !strings.Contains(read(owner), `"photos_shown":false`) {
		t.Error("the entry is shown to a new client")
	}
}
