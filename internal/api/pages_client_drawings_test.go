package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

const previewPath = "/api/v1/pages/matrix/artifact/client-preview"

// clientDrawingRig is an App whose client also gets the drawing garden.dxf.
type clientDrawingRig struct {
	*clientMatrix
	p *artifactDrawings
	// plot is what the server makes of a drawing.
	plot func() (cadcraft.Plotted, error)
}

func newClientDrawingRig(t *testing.T) *clientDrawingRig {
	t.Helper()
	rig := &clientDrawingRig{clientMatrix: newClientMatrix(t)}
	rig.plot = func() (cadcraft.Plotted, error) {
		return cadcraft.Plotted{PDF: []byte("%PDF first"), Pages: 2, Missing: map[string]int{cadcraft.MissingImage: 1}, Unchecked: 3}, nil
	}
	rig.p = newArtifactDrawings(rig.f.r.pages, func() craftengine.Engine { return stubCAD{strings.Repeat("a", 64)} })
	rig.p.plot = func(context.Context, craftengine.Engine, []byte) (cadcraft.Plotted, error) { return rig.plot() }
	rig.f.r.pages.drawings = rig.p
	rig.shareDrawing()
	return rig
}

func (rig *clientDrawingRig) shareDrawing() {
	rig.f.t.Helper()
	body := strings.Replace(clientApp(rig.latest(), "Style"), `{\"id\":\"team\"`, `{\"id\":\"ground\",\"type\":\"drawing\",\"title\":\"Ground plan\",\"file\":\"garden.dxf\"},{\"id\":\"team\"`, 1)
	if !strings.Contains(body, "Ground plan") {
		rig.f.t.Fatal("no drawing in the App")
	}
	rig.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", body, 200)
	rig.shared = rig.latest()
	rig.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, rig.shared, rig.shared), 200)
}

func (rig *clientDrawingRig) work() {
	rig.f.t.Helper()
	for len(rig.p.queue) > 0 {
		if err := rig.p.admit(rig.f.t.Context(), <-rig.p.queue); err != nil {
			rig.f.t.Fatal(err)
		}
	}
	if err := rig.p.drain(rig.f.t.Context()); err != nil {
		rig.f.t.Fatal(err)
	}
}

func (rig *clientDrawingRig) release() (out clientReleaseResponse) {
	rig.f.t.Helper()
	if err := json.Unmarshal(rig.must("author", "GET", releasePath, "", 200).Body.Bytes(), &out); err != nil {
		rig.f.t.Fatal(err)
	}
	return out
}

func (rig *clientDrawingRig) choice(files string) string {
	return fmt.Sprintf(`"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":[%s]}`, rig.shared, files)
}

func (rig *clientDrawingRig) approveWith(base int, files string) *httptest.ResponseRecorder {
	return rig.do("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":%d,`, base)+rig.choice(files))
}

func clientAppReply(t *testing.T, raw []byte) (out clientAppResponse) {
	t.Helper()
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}

func TestClientGetsTheCopyOfADrawingMadeAtApproval(t *testing.T) {
	rig := newClientDrawingRig(t)
	c := rig.invite("jana@example.com", "").signIn()

	offer := rig.release().Shared
	if len(offer.Drawings) != 1 || offer.Drawings[0].Title != "Ground plan" || offer.Drawings[0].State != "pending" {
		t.Fatalf("offer: %+v", offer.Drawings)
	}
	rig.work()
	offer = rig.release().Shared
	d := offer.Drawings[0]
	if d.State != "ready" || d.Path != "garden.dxf" || d.Unchecked != 3 || d.Missing["image"] != 1 || d.PDF.Pages != 2 {
		t.Fatalf("ready offer: %+v", d)
	}
	for _, file := range offer.Files {
		if file.Path == "garden.dxf" && file.Used {
			t.Error("the original of the drawing is offered as a file the App shows")
		}
	}

	previewed := rig.must("author", "POST", previewPath, "{"+rig.choice(`"plan.pdf"`), 200).Body.Bytes()
	var preview struct {
		App json.RawMessage `json:"app"`
	}
	if err := json.Unmarshal(previewed, &preview); err != nil {
		t.Fatal(err)
	}
	if rr := rig.approveWith(1, `"plan.pdf"`); rr.Code != 200 {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	current := rig.release().Current
	if len(current.Drawings) != 1 || current.Drawings[0].Unchecked != 3 || current.Drawings[0].Missing["image"] != 1 || current.Drawings[0].PDF.SHA256 != d.PDF.SHA256 {
		t.Fatalf("approved: %+v", current.Drawings)
	}

	raw := c.do("GET", "/app", "").Body.Bytes()
	app := clientAppReply(t, raw)
	if len(app.Drawings) != 1 {
		t.Fatalf("the client: %s", raw)
	}
	got := app.Drawings[0]
	if got.Path != "garden.dxf" || got.Pages != 2 || got.Unchecked != 3 || got.Missing["image"] != 1 || got.URL != "/api/v1/client/"+c.id+"/files/"+d.PDF.SHA256 {
		t.Fatalf("drawing of the client: %+v", got)
	}
	// The original is for a client only when the owner says so.
	original := ""
	for _, file := range offer.Files {
		if file.Path == "garden.dxf" {
			original = file.SHA256
		}
	}
	if slices.ContainsFunc(app.Attachments, func(f clientAttachment) bool { return f.Path == "garden.dxf" }) || c.do("GET", "/files/"+original, "").Code != 404 {
		t.Error("the client gets the original")
	}
	pdf := c.do("GET", "/files/"+got.SHA256, "")
	if h := pdf.Header(); pdf.Code != 200 || pdf.Body.String() != "%PDF first" || h.Get("Content-Type") != "application/pdf" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Disposition"), "garden.pdf") {
		t.Errorf("PDF: %d %v %s", pdf.Code, h, pdf.Body)
	}
	// The preview, made before the approval, gave the same but for the address.
	before := clientAppReply(t, preview.App)
	if len(before.Drawings) != 1 {
		t.Fatalf("preview: %s", preview.App)
	}
	address := before.Drawings[0].URL
	files := func(raw []byte) (attachments, drawings string) {
		var app struct{ Attachments, Drawings []map[string]any }
		if err := json.Unmarshal(raw, &app); err != nil {
			t.Fatal(err)
		}
		for _, list := range [][]map[string]any{app.Attachments, app.Drawings} {
			for _, file := range list {
				if file["url"] == nil || file["url"] == "" {
					t.Errorf("no address: %v", file)
				}
				delete(file, "url")
			}
		}
		return fmt.Sprint(app.Attachments), fmt.Sprint(app.Drawings)
	}
	ownerFiles, ownerDrawings := files(preview.App)
	if clientFiles, clientDrawings := files(raw); ownerFiles != clientFiles || ownerDrawings != clientDrawings {
		t.Errorf("preview:\n%s\n%s\nclient:\n%s\n%s", ownerFiles, ownerDrawings, clientFiles, clientDrawings)
	}
	if rr := rig.do("author", "GET", address, ""); rr.Code != 200 || rr.Body.String() != "%PDF first" || rr.Header().Get("Content-Type") != "application/pdf" {
		t.Errorf("PDF of the preview: %d %s", rr.Code, rr.Body)
	}
	if rr := rig.do("editor", "GET", address, ""); rr.Code == 200 {
		t.Error("an editor opens the preview")
	}

	// Another plot, or none, changes nothing for the client.
	mustExec(t, rig.f.db, `DELETE FROM artifact_drawings`)
	rig.plot = func() (cadcraft.Plotted, error) { return cadcraft.Plotted{PDF: []byte("%PDF second"), Pages: 1}, nil }
	rig.release()
	rig.work()
	second := rig.release().Shared.Drawings[0].PDF.SHA256
	if again := clientAppReply(t, c.do("GET", "/app", "").Body.Bytes()); again.Drawings[0].SHA256 != got.SHA256 || c.do("GET", "/files/"+got.SHA256, "").Body.String() != "%PDF first" || c.do("GET", "/files/"+second, "").Code != 404 {
		t.Error("the client follows the server's drawing instead of the approved one")
	}

	// The next approval takes its place.
	if rr := rig.approveWith(2, `"garden.dxf"`); rr.Code != 200 {
		t.Fatalf("approve again: %d %s", rr.Code, rr.Body)
	}
	if c.do("GET", "/files/"+got.SHA256, "").Code != 404 || c.do("GET", "/files/"+second, "").Body.String() != "%PDF second" || c.do("GET", "/files/"+original, "").Code != 200 {
		t.Error("the new release does not give the new drawing and the original")
	}
	if n := rig.count(`SELECT count(*) FROM artifact_client_release_drawings`); n != 1 {
		t.Errorf("%d copies are kept, want 1", n)
	}
	// Without the drawing in the App nothing of it is left.
	rig.shareApp("Style")
	if rr := rig.approveWith(3, ""); rr.Code != 200 || rig.count(`SELECT count(*) FROM artifact_client_release_drawings`) != 0 || c.do("GET", "/files/"+second, "").Code != 404 {
		t.Errorf("a release without drawings keeps one: %d %s", rr.Code, rr.Body)
	}
}

func TestDrawingThatIsNotReadyIsNotApproved(t *testing.T) {
	rig := newClientDrawingRig(t)
	refused := func(what, state, reason, says string) {
		t.Helper()
		rr := rig.approveWith(1, "")
		var body struct {
			Error, Code string
			Drawings    []clientDrawing
		}
		if json.Unmarshal(rr.Body.Bytes(), &body) != nil || rr.Code != 409 || body.Code != "client_drawings_not_ready" || len(body.Drawings) != 1 {
			t.Fatalf("%s: %d %s", what, rr.Code, rr.Body)
		}
		if d := body.Drawings[0]; d.State != state || d.Reason != reason || d.Title != "Ground plan" || !strings.Contains(body.Error, "Ground plan") || !strings.Contains(body.Error, says) {
			t.Errorf("%s: %s", what, rr.Body)
		}
		// The owner can still look at the rest of the App.
		var preview clientPreviewResponse
		if err := json.Unmarshal(rig.must("author", "POST", previewPath, "{"+rig.choice(`"plan.pdf"`), 200).Body.Bytes(), &preview); err != nil || preview.App.Drawings == nil || len(preview.App.Drawings) != 0 || len(preview.App.Attachments) != 1 {
			t.Errorf("%s: preview %+v %v", what, preview.App, err)
		}
		if n := rig.count(`SELECT release FROM artifact_client_releases`); n != 1 {
			t.Errorf("%s: release %d", what, n)
		}
	}
	refused("not plotted", "pending", "", "still being prepared")
	rig.p.outSince.Store(time.Now().Add(-artifactDrawingOutage).UnixNano())
	refused("the engine is out", "refused", "server", "by the server right now")
	rig.p.outSince.Store(0)
	rig.plot = func() (cadcraft.Plotted, error) {
		return cadcraft.Plotted{}, &cadcraft.DimensionError{Dimensions: []cadcraft.WrongDimension{{Kind: "length", Value: "4200"}}}
	}
	rig.work()
	refused("wrong dimension", "refused", "dimension", "another number")
	if d := rig.release().Shared.Drawings[0]; len(d.Dimensions) != 1 || d.Dimensions[0].Value != "4200" {
		t.Errorf("the owner is not told which dimension: %+v", d)
	}
	mustExec(t, rig.f.db, `DELETE FROM artifact_drawings`)
	rig.p.engine = func() craftengine.Engine { return nil }
	refused("no CAD application", "unavailable", "", "CAD application")
}

func TestApprovedDrawingsCountAgainstTheStorageLimit(t *testing.T) {
	rig := newClientDrawingRig(t)
	rig.release()
	rig.work()
	used := rig.count(`SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id=?`, rbacWS)
	limit := rig.count(`SELECT max_bytes FROM artifact_storage_workspaces WHERE workspace_id=?`, rbacWS)
	mustExec(t, rig.f.db, `UPDATE artifact_storage_workspaces SET max_bytes=used_bytes+10 WHERE workspace_id=?`, rbacWS)
	wantRefusal(t, rig.approveWith(1, ""), 413, "artifact_storage_quota")
	if rig.count(`SELECT release FROM artifact_client_releases`) != 1 || rig.count(`SELECT count(*) FROM artifact_client_release_drawings`) != 0 {
		t.Error("the refused approval left something")
	}
	mustExec(t, rig.f.db, `UPDATE artifact_storage_workspaces SET max_bytes=? WHERE workspace_id=?`, limit, rbacWS)
	if rr := rig.approveWith(1, ""); rr.Code != 200 {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	want := used + len("%PDF first") + len("garden.dxf") + 128
	if got := rig.count(`SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id=?`, rbacWS); got != want {
		t.Errorf("used %d, want %d", got, want)
	}
	mustExec(t, rig.f.db, `DELETE FROM pages WHERE id=?`, rig.page)
	if rig.count(`SELECT count(*) FROM artifact_client_release_drawings`) != 0 {
		t.Error("the copy outlives its App")
	}
}
