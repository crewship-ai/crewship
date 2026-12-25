package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const clientDiaryRelease = `"collections":{"diary":["title"]},"forms":[],"files":[]`

// clientDiary shares an App with a diary and approves it for clients. photos is
// what its cards say about photos.
func (m *clientMatrix) clientDiary(photos, choice string) {
	m.f.t.Helper()
	app := fmt.Sprintf(`{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[{"id":"d","type":"cards","source":{"collection":"diary"},"fields":{"title":"title"}%s}]}]}`, photos)
	raw, _ := json.Marshal(map[string]any{"base_version": m.latest(), "entrypoint": "app.json", "files": []map[string]string{
		{"path": "app.json", "media_type": "application/json", "content": app},
		{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["diary","sales","internal"]}`}}})
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", string(raw), 200)
	m.shared = m.latest()
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.shared, m.shared), 200)
	release := m.count(`SELECT release FROM artifact_client_releases WHERE page_id=?`, m.page)
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":%d,"version":%d,%s}`, release, m.shared, choice), 200)
}

// photoOn gives a row a photo whose two copies hold these texts.
func (m *clientMatrix) photoOn(collection, document, large, small string) (digests [2]string) {
	m.f.t.Helper()
	for i, text := range []string{large, small} {
		sum := sha256.Sum256([]byte(text))
		digests[i] = hex.EncodeToString(sum[:])
		name, err := attachmentBlobPath(m.f.r.pages.storagePath, rbacWS, digests[i])
		if err == nil {
			err = os.MkdirAll(filepath.Dir(name), 0o750)
		}
		if err == nil {
			err = os.WriteFile(name, []byte(text), 0o640)
		}
		if err != nil {
			m.f.t.Fatal(err)
		}
		mustExec(m.f.t, m.f.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,?)`, rbacWS, m.page, digests[i], len(text))
	}
	mustExec(m.f.t, m.f.db, `INSERT INTO artifact_entry_photos(workspace_id,page_id,collection,document_id,position,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,added_by,added_at)
		VALUES(?,?,?,?,0,?,2560,1920,?,640,480,'image/jpeg','Alt of '||?,'author','2026-12-22T10:00:00Z')`, rbacWS, m.page, collection, document, digests[0], digests[1], document)
	return digests
}

// A client gets a photo only with a row they see, and only when the approved
// version shows photos in the cards of its collection. The preview of the owner
// gives the same.
func TestClientGetsPhotosOfTheRowsTheySee(t *testing.T) {
	m := newClientMatrix(t)
	seedDataRow(t, m, "diary", "2026-12-20", `{"title":"Beds","note":"for the team"}`)
	seedDataRow(t, m, "diary", "2026-12-21", `{"title":"WAITING"}`)
	seedDataRow(t, m, "sales", "job", `{"amount":1}`)
	beds := m.photoOn("diary", "2026-12-20", "beds large", "beds small")
	waiting := m.photoOn("diary", "2026-12-21", "waiting large", "waiting small")
	other := m.photoOn("sales", "job", "sales large", "sales small")
	set := func(document, state string) {
		t.Helper()
		mustExec(t, m.f.db, `UPDATE artifact_data_documents SET `+state+` WHERE page_id=? AND id=?`, m.page, document)
	}
	const shown, held = `awaits_show=0,shown_at='2026-12-22T11:00:00Z'`, `awaits_show=1,shown_at=NULL`
	set("2026-12-20", shown)
	set("2026-12-21", held)
	set("job", shown)

	m.clientDiary(`,"photos":true`, clientDiaryRelease)
	c := m.invite("jana@example.com", "").signIn()
	data := func() string {
		t.Helper()
		rr := c.do("GET", "/data", "")
		if rr.Code != 200 {
			t.Fatalf("data: %d %s", rr.Code, rr.Body)
		}
		return strings.TrimSpace(rr.Body.String())
	}
	previewOf := func(choice string) (string, func(string) int) {
		t.Helper()
		var preview struct{ Data json.RawMessage }
		if err := json.Unmarshal(m.must("author", "POST", previewPath, fmt.Sprintf(`{"version":%d,%s}`, m.shared, choice), 200).Body.Bytes(), &preview); err != nil {
			t.Fatal(err)
		}
		address := func(sha string) string {
			return fmt.Sprintf("/api/v1/pages/@%s/artifact/client-preview/files/%s?version=%d&workspace_id=%s", m.page, sha, m.shared, rbacWS)
		}
		text := string(preview.Data)
		for _, sha := range append(append(beds[:], waiting[:]...), other[:]...) {
			raw, _ := json.Marshal(address(sha))
			text = strings.ReplaceAll(text, string(raw), `"/api/v1/client/`+c.id+`/files/`+sha+`"`)
		}
		return text, func(sha string) int { return m.do("author", "GET", address(sha), "").Code }
	}
	gone := func(what string, digests ...string) {
		t.Helper()
		for _, sha := range digests {
			if rr := c.do("GET", "/files/"+sha, ""); rr.Code != 404 || !strings.Contains(rr.Body.String(), "client_not_found") {
				t.Errorf("%s: %d %s", what, rr.Code, rr.Body)
			}
		}
	}

	row := fmt.Sprintf(`{"id":"#1","value":{"title":"Beds"},"photos":[{"alt":"Alt of 2026-12-20","media_type":"image/jpeg","large":{"sha256":"%[1]s","width":2560,"height":1920,"url":"/api/v1/client/%[3]s/files/%[1]s"},"small":{"sha256":"%[2]s","width":640,"height":480,"url":"/api/v1/client/%[3]s/files/%[2]s"}}]}`, beds[0], beds[1], c.id)
	want := fmt.Sprintf(`{"release":2,"collections":[{"collection":"diary","documents":[%s]}]}`, row)
	if got := data(); got != want {
		t.Errorf("data:\n%s\nwant\n%s", got, want)
	}
	for i, text := range []string{"beds large", "beds small"} {
		rr := c.do("GET", "/files/"+beds[i], "")
		if rr.Code != 200 || rr.Body.String() != text || rr.Header().Get("Content-Type") != "image/jpeg" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("photo %d: %d %v %s", i, rr.Code, rr.Header(), rr.Body)
		}
	}
	gone("waiting or not approved", append(waiting[:], other[:]...)...)
	preview, code := previewOf(clientDiaryRelease)
	if strings.Replace(preview, `"release":3`, `"release":2`, 1) != want {
		t.Errorf("preview:\n%s\nwant\n%s", preview, want)
	}
	if code(beds[0]) != 200 || code(waiting[0]) != 404 || code(other[0]) != 404 {
		t.Errorf("photos of the preview: %d %d %d", code(beds[0]), code(waiting[0]), code(other[0]))
	}

	// Hidden again, both are gone at once, and so is the row.
	set("2026-12-20", held)
	if got := data(); got != `{"release":2,"collections":[{"collection":"diary","documents":[]}]}` {
		t.Errorf("hidden: %s", got)
	}
	gone("hidden", beds[:]...)
	if code(beds[0]) != 404 {
		t.Errorf("hidden in the preview: %d", code(beds[0]))
	}
	set("2026-12-20", shown)

	// The collection is not in the approved choice.
	m.clientDiary(`,"photos":true`, `"collections":{},"forms":[],"files":[]`)
	if got := data(); strings.Contains(got, "photos") {
		t.Errorf("not approved: %s", got)
	}
	gone("not approved", beds[:]...)

	// The approved version shows the rows without photos.
	for _, off := range []string{``, `,"photos":false`} {
		m.clientDiary(off, clientDiaryRelease)
		if got := data(); !strings.Contains(got, `{"id":"#1","value":{"title":"Beds"}}`) || strings.Contains(got, "photos") {
			t.Errorf("%q: %s", off, got)
		}
		gone("no card with photos", beds[:]...)
		if preview, code := previewOf(clientDiaryRelease); strings.Contains(preview, "photos") || code(beds[0]) != 404 {
			t.Errorf("%q in the preview: %d %s", off, code(beds[0]), preview)
		}
	}

	// A newer version does not count until it is approved.
	m.clientDiary(`,"photos":true`, clientDiaryRelease)
	if rr := c.do("GET", "/files/"+beds[0], ""); rr.Code != 200 {
		t.Errorf("approved again: %d %s", rr.Code, rr.Body)
	}
	m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200)
	c.want(c.do("GET", "/data", ""), 404, "client_link_unavailable")
	c.want(c.do("GET", "/files/"+beds[0], ""), 404, "client_link_unavailable")
}

// Cards that name nothing approved are left out of the App, so the client does
// not get their photos either, although a table of the same rows stays.
func TestClientGetsNoPhotosOfCardsThatAreLeftOut(t *testing.T) {
	m := newClientMatrix(t)
	seedDataRow(t, m, "diary", "2026-12-20", `{"title":"Beds","note":"dry"}`)
	beds := m.photoOn("diary", "2026-12-20", "beds large", "beds small")
	const table = `,"photos":true},{"id":"t","type":"table","title":"Notes","source":{"collection":"diary"},"columns":[{"field":"note","label":"Note"}]`
	m.clientDiary(table, `"collections":{"diary":["note"]},"forms":[],"files":[]`)
	c := m.invite("jana@example.com", "").signIn()
	if app, raw := c.app(); strings.Contains(raw, "cards") || !strings.Contains(raw, "Notes") || app.Release != 2 {
		t.Fatalf("app: %s", raw)
	}
	if got := strings.TrimSpace(c.do("GET", "/data", "").Body.String()); got != `{"release":2,"collections":[{"collection":"diary","documents":[{"id":"#1","value":{"note":"dry"}}]}]}` {
		t.Errorf("data: %s", got)
	}
	c.want(c.do("GET", "/files/"+beds[0], ""), 404, "client_not_found")

	m.clientDiary(table, `"collections":{"diary":["title","note"]},"forms":[],"files":[]`)
	c.want(c.do("GET", "/files/"+beds[0], ""), 200, "")
}
