package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

func photoForm(change, name, file string) (body, contentType string) {
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	_ = form.WriteField("change", change)
	part, _ := form.CreateFormFile("file", name)
	_, _ = io.WriteString(part, file)
	_ = form.Close()
	return b.String(), form.FormDataContentType()
}

// send posts body as user; wrap may change what the server reads.
func (g *entryPhotosRig) send(user string, session bool, day, body, contentType string, wrap func(io.Reader) io.Reader) *httptest.ResponseRecorder {
	return g.person(user, "POST", "/api/v1/pages/garden/artifact/data/diary/"+day+"/photos/add", "", session, func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = strings.NewReader(body)
		if wrap != nil {
			reader = wrap(reader)
		}
		r.Body, r.ContentLength = io.NopCloser(reader), int64(len(body))
		r.Header.Set("Content-Type", contentType)
		g.router.pages.AddArtifactEntryPhoto(w, r)
	})
}

func (g *entryPhotosRig) upload(user string, session bool, file string) *httptest.ResponseRecorder {
	body, contentType := photoForm(`{"version":2,"alt":" Phone "}`, "IMG_1.jpg", file)
	return g.send(user, session, "2026-12-22", body, contentType, nil)
}

func (g *entryPhotosRig) remove(user string, session bool, sha string, version int64) *httptest.ResponseRecorder {
	return g.person(user, "DELETE", fmt.Sprintf("/api/v1/pages/garden/artifact/data/diary/2026-12-22/photos/%s?row_version=%d", sha, version), "", session, g.router.pages.RemoveArtifactEntryPhoto)
}

func entryReply(t *testing.T, w *httptest.ResponseRecorder) (d entryDocument) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return d
}

func TestArtifactEntryPhotoFromADevice(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	t.Setenv("TMPDIR", t.TempDir())
	owner, editor := g.f.a.HumanUserID, g.f.rig.adminID
	one, two := phonePhoto(t, 900, 600, 31), phonePhoto(t, 300, 200, 32)
	contentReply(t, g.add("2026-12-22", "Beds", 0, ""), 200)

	d := entryReply(t, g.upload(owner, true, one))
	if d.Version != 2 || len(d.Photos) != 1 || d.Photos[0].Alt != "Phone" || d.Photos[0].Large.Width != 900 || d.PhotosShown == nil || !*d.PhotosShown {
		t.Fatalf("added: %+v", d)
	}
	// The answer got lost: the same file again adds nothing. Its digest stays
	// on the server.
	again, sum := g.upload(owner, true, one), sha256.Sum256([]byte(one))
	if strings.Contains(again.Body.String(), hex.EncodeToString(sum[:])) {
		t.Error("the answer names the file that was sent")
	}
	if d = entryReply(t, again); d.Version != 2 || len(d.Photos) != 1 {
		t.Fatalf("repeated: %+v", d)
	}
	if d = entryReply(t, g.upload(owner, true, two)); d.Version != 3 || len(d.Photos) != 2 || d.Photos[0].Large.Width != 900 || !*d.PhotosShown {
		t.Fatalf("second, at the end: %+v", d)
	}
	for name, b := range g.stored(t) {
		if bytes.Contains(b, []byte("GPS")) {
			t.Errorf("%s says where it was taken", name)
		}
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Errorf("%d temporary files", len(left))
	}
	if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action=?`, auditActionArtifactPhotoAdded); n != 2 {
		t.Errorf("%d records of adding", n)
	}
	// A person has changed the entry, so the agent no longer writes it.
	if out := contentReply(t, g.add("2026-12-22", "Mine", 3, `[]`), 409); out["code"] != "entry_of_others" {
		t.Errorf("the agent after a person: %v", out)
	}

	// Removing asks for the version the person saw.
	first := d.Photos[0].Large.SHA256
	if w := g.remove(owner, true, first, 2); w.Code != 409 {
		t.Errorf("an old version: %d", w.Code)
	}
	if w := g.remove(owner, true, strings.Repeat("0", 64), 3); w.Code != 404 {
		t.Errorf("an unknown photo: %d", w.Code)
	}
	if w := g.person(owner, "DELETE", "/api/v1/pages/garden/artifact/data/diary/2026-12-22/photos/"+first, "", true, g.router.pages.RemoveArtifactEntryPhoto); w.Code != 400 {
		t.Errorf("without a version: %d", w.Code)
	}
	if d = entryReply(t, g.remove(owner, true, first, 3)); d.Version != 4 || len(d.Photos) != 1 || d.Photos[0].Large.Width != 300 || !*d.PhotosShown {
		t.Fatalf("removed: %+v", d)
	}
	if d = entryReply(t, g.upload(owner, true, one)); len(d.Photos) != 2 || d.Photos[1].Large.Width != 900 {
		t.Fatalf("again after removing: %+v", d)
	}

	// Somebody with Edit may do both, and the owner has to look again.
	g.grant(t, g.page, "user", editor, "write")
	if d = entryReply(t, g.upload(editor, true, phonePhoto(t, 200, 200, 33))); *d.PhotosShown || len(d.Photos) != 3 {
		t.Fatalf("by an editor: %+v", d)
	}
	if d = entryReply(t, g.upload(owner, true, phonePhoto(t, 200, 200, 34))); *d.PhotosShown {
		t.Error("the owner's photo showed what the editor added")
	}
	show := func() {
		t.Helper()
		if w := g.request(owner, "POST", "data/diary/2026-12-22/photos/show", fmt.Sprintf(`{"version":%d}`, d.Version), true); w.Code != 200 {
			t.Fatalf("show: %d %s", w.Code, w.Body)
		}
	}
	show()
	if d = entryReply(t, g.remove(editor, true, d.Photos[2].Large.SHA256, d.Version)); !*d.PhotosShown {
		t.Error("the entry waits because an editor removed a photo")
	}
	if d = entryReply(t, g.upload(owner, false, phonePhoto(t, 200, 200, 35))); *d.PhotosShown {
		t.Error("a token of the owner counts as the owner")
	}
	for len(d.Photos) > 0 { // to the last
		d = entryReply(t, g.remove(owner, true, d.Photos[0].Large.SHA256, d.Version))
	}
	if d.PhotosShown == nil || *d.PhotosShown {
		t.Error("the entry stopped waiting with its last photo")
	}

	g.grant(t, g.page, "user", g.reader(t), "comment")
	if w := g.upload("reader", true, one); w.Code/100 != 4 {
		t.Errorf("a reader adds: %d", w.Code)
	}
	if w := g.remove("reader", true, first, d.Version); w.Code/100 != 4 {
		t.Errorf("a reader removes: %d", w.Code)
	}
}

func (g *entryPhotosRig) reader(t *testing.T) string {
	mustExec(t, g.f.rig.db, `INSERT INTO users(id,email) VALUES('reader','reader@example.test')`)
	mustExec(t, g.f.rig.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('reader-m',?,'reader','MEMBER')`, g.f.a.WorkspaceID)
	return "reader"
}

func TestArtifactEntryPhotoUploadRefusals(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	t.Setenv("TMPDIR", t.TempDir())
	owner := g.f.a.HumanUserID
	good := phonePhoto(t, 300, 200, 41)
	contentReply(t, g.add("2026-12-22", "Beds", 0, ""), 200)
	refused := func(name string, w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if w.Code != status || code != "" && !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, status, code)
		}
		if n := g.count(t, `SELECT count(*) FROM artifact_entry_photos`); n != 0 || len(g.stored(t)) != 0 {
			t.Errorf("%s: %d photos, %d files", name, n, len(g.stored(t)))
		}
		if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
			t.Errorf("%s: %d temporary files", name, len(left))
		}
	}
	form := func(change, file string) (string, string) { return photoForm(change, "a.jpg", file) }
	body, kind := form(`{"version":2}`, good)

	refused("a file that only says it is a photo", g.upload(owner, true, "%PDF-1.7 not a photo"), 422, photo.CodeType)
	refused("a torn photo", g.upload(owner, true, good[:900]), 422, photo.CodeDamaged)
	refused("no such entry", g.send(owner, true, "2026-12-21", body, kind, nil), 404, "")
	old, oldKind := form(`{"version":1}`, good)
	refused("an old version of the App", g.send(owner, true, "2026-12-22", old, oldKind, nil), 409, "")
	odd, oddKind := form(`{"version":2,"photo":"x"}`, good)
	refused("an unknown field", g.send(owner, true, "2026-12-22", odd, oddKind, nil), 400, "")
	refused("not a form", g.send(owner, true, "2026-12-22", `{"version":2}`, "application/json", nil), 400, "upload_incomplete")
	refused("the connection ends", g.send(owner, true, "2026-12-22", body, kind, func(r io.Reader) io.Reader {
		return io.MultiReader(io.LimitReader(r, int64(len(body)/2)), iotest.ErrReader(io.ErrUnexpectedEOF))
	}), 400, "upload_incomplete")
	big, bigKind := form(`{"version":2}`, good+strings.Repeat("\x00", photo.MaxBytes+100<<10))
	refused("too large", g.send(owner, true, "2026-12-22", big, bigKind, nil), 422, photo.CodeSize)

	// Nobody would see it: the App shows this collection without photos.
	g.publish(t, 2, diaryApp)
	hidden, hiddenKind := form(`{"version":3}`, good)
	refused("a card without photos", g.send(owner, true, "2026-12-22", hidden, hiddenKind, nil), 409, "entry_photos_not_shown")
	g.publish(t, 3, strings.Replace(diaryApp, `"type":"cards"`, `"type":"cards","photos":true`, 1))
	body, kind = form(`{"version":4}`, good)

	// The right goes while the photo is on its way.
	g.grant(t, g.page, "user", g.f.rig.adminID, "write")
	var once sync.Once
	refused("Edit taken away meanwhile", g.send(g.f.rig.adminID, true, "2026-12-22", body, kind, func(r io.Reader) io.Reader {
		return readHook{r, func(read int) {
			if read > len(body)/2 {
				once.Do(func() { mustExec(t, g.f.rig.db, `DELETE FROM page_grants WHERE subject_id=?`, g.f.rig.adminID) })
			}
		}, new(int)}
	}), 403, "")

	// A slow phone holds none of the places for cleaning, only its own.
	var held []func()
	for range maxPersonPhotoUploads {
		end := beginEntryPhotoUpload(owner, 1)
		if end == nil {
			t.Fatal("no place for one person")
		}
		held = append(held, end)
	}
	w := g.upload(owner, true, good)
	refused("one too many at once", w, 503, photo.CodeBusy)
	if w.Header().Get("Retry-After") == "" {
		t.Error("nothing says when to try again")
	}
	if end := beginEntryPhotoUpload("somebody-else", 1); end == nil {
		t.Error("one person's photos stop another's")
	} else {
		end()
	}
	place, err := photo.Begin()
	if err != nil {
		t.Fatalf("uploads on their way hold a place: %v", err)
	}
	place.End()
	for _, end := range held {
		end()
	}
	if beginEntryPhotoUpload(owner, maxPersonPhotoUploadBytes+1) != nil {
		t.Error("too many bytes at once")
	}
	if len(entryPhotoUploads.people) != 0 {
		t.Errorf("left behind: %v", entryPhotoUploads.people)
	}
}

func TestArtifactEntryPhotoUploadLimits(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	owner := g.f.a.HumanUserID
	contentReply(t, g.add("2026-12-22", "Beds", 0, ""), 200)
	// Two people, neither knowing the other's version: both photos stay.
	g.grant(t, g.page, "user", g.f.rig.adminID, "write")
	replies := make([]*httptest.ResponseRecorder, 2)
	files := []string{phonePhoto(t, 64, 64, 1), phonePhoto(t, 64, 64, 2)}
	for i, user := range []string{owner, g.f.rig.adminID} {
		body, kind := photoForm(`{"version":2}`, "a.jpg", files[i])
		replies[i] = g.send(user, true, "2026-12-22", body, kind, nil)
	}
	store := artifacts.NewDataStore(g.f.rig.db, artifacts.DataOptions{Enabled: true})
	k := artifacts.VersionKey{WorkspaceID: g.f.a.WorkspaceID, PageID: g.page}
	for _, w := range replies {
		entryReply(t, w)
	}
	var last entryDocument
	for i := 3; i <= 10; i++ {
		last = entryReply(t, g.upload(owner, true, phonePhoto(t, 64, 64, uint8(i))))
	}
	if len(last.Photos) != 10 {
		t.Fatalf("%d photos", len(last.Photos))
	}
	if out := contentReply(t, g.upload(owner, true, phonePhoto(t, 64, 64, 11)), 409); out["code"] != "entry_photos_full" {
		t.Errorf("the eleventh: %v", out)
	}
	if d := entryReply(t, g.upload(owner, true, files[0])); d.Version != last.Version {
		t.Error("a repeat in a full entry is not a repeat")
	}

	last = entryReply(t, g.remove(owner, true, last.Photos[0].Large.SHA256, last.Version))
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,?)`, k.WorkspaceID, k.PageID, strings.Repeat("f", 64), 1<<30-10)
	if w := g.upload(owner, true, phonePhoto(t, 64, 64, 12)); w.Code != 413 || !strings.Contains(w.Body.String(), `"code":"app_full"`) {
		t.Errorf("a full App: %d %s", w.Code, w.Body)
	}
	docs, err := store.Read(t.Context(), k, "diary", func(ctx context.Context, tx *sql.Tx) (string, error) { return owner, nil })
	if err != nil || len(docs) != 1 || len(docs[0].Photos) != 9 || docs[0].Version != last.Version {
		t.Fatalf("after a refusal: %+v %v", docs, err)
	}
}

type readHook struct {
	r    io.Reader
	hook func(read int)
	n    *int
}

func (r readHook) Read(p []byte) (int, error) {
	n, err := r.r.Read(p[:min(len(p), 256)])
	*r.n += n
	r.hook(*r.n)
	return n, err
}
