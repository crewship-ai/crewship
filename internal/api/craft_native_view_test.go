package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// viewRig is a picturePreviewRig whose drawings are plotted by name only.
type viewRig struct {
	contentPreviewRig
	plots *artifactDrawings
	fail  error
}

func newViewRig(t *testing.T, app string) *viewRig {
	t.Helper()
	for _, tc := range picturePreviewCases {
		if tc.app != app {
			continue
		}
		rig := &viewRig{contentPreviewRig: newPicturePreviewRig(t, tc)}
		rig.plots = newArtifactDrawings(rig.d.human.pages, func() craftengine.Engine { return stubCAD{strings.Repeat("a", 64)} })
		rig.plots.plot = func(_ context.Context, _ craftengine.Engine, dxf []byte) (cadcraft.Plotted, error) {
			return cadcraft.Plotted{PDF: append([]byte("%PDF of "), dxf...), Pages: 1, Missing: map[string]int{cadcraft.MissingImage: 1}, Unchecked: 2}, rig.fail
		}
		rig.d.human.pages.drawings = rig.plots
		return rig
	}
	t.Fatalf("no document of %s", app)
	return nil
}

func (rig *viewRig) view(ctx context.Context, pdf string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-doc/craft/view?pdf="+pdf, nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-doc")
	w := httptest.NewRecorder()
	rig.d.view(w, r)
	return w
}

func (rig *viewRig) state(t *testing.T, ctx context.Context) (out craftNativeViewResponse) {
	t.Helper()
	w := rig.view(ctx, "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return out
}

func (rig *viewRig) work(t *testing.T) {
	t.Helper()
	for len(rig.plots.queue) > 0 {
		if err := rig.plots.admit(t.Context(), <-rig.plots.queue); err != nil {
			t.Fatal(err)
		}
	}
	if err := rig.plots.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (rig *viewRig) rows(t *testing.T) (n int) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT count(*) FROM artifact_drawings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCraftViewFollowsTheReadersVersion(t *testing.T) {
	for _, app := range []string{craftapps.PDF, craftapps.CAD} {
		t.Run(app, func(t *testing.T) {
			rig := newViewRig(t, app)
			reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
			if w := rig.view(reader, ""); w.Code != 404 {
				t.Fatalf("without a grant: %d", w.Code)
			}
			mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-doc','user',?,'read',?)`, UserFromContext(reader).ID, rig.userID)
			if app == craftapps.CAD {
				for _, ctx := range []context.Context{rig.owner, reader} {
					if out := rig.state(t, ctx); out.State != "pending" || out.RetryAfterMS == 0 {
						t.Fatalf("before the plot: %+v", out)
					}
				}
				rig.work(t)
			}
			own, shared := rig.state(t, rig.owner), rig.state(t, reader)
			if own.State != "ready" || own.Version != "2" || shared.State != "ready" || shared.Version != "1" || own.PDF == shared.PDF {
				t.Fatalf("%+v\n%+v", own, shared)
			}
			if app == craftapps.CAD && (own.Unchecked != 2 || shared.Unchecked != 0 || shared.Missing["image"] != 1) {
				t.Fatalf("what the plot lacks: %+v %+v", own, shared)
			}
			w := rig.view(reader, shared.PDF)
			if h := w.Header(); w.Code != 200 || w.Body.Len() == 0 || h.Get("Content-Type") != "application/pdf" || h.Get("X-Content-Type-Options") != "nosniff" ||
				h.Get("Cache-Control") != "private, no-cache" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
				t.Fatalf("bytes: %d %v", w.Code, h)
			}
			// A digest never selects a version this reader does not see.
			if w := rig.view(reader, own.PDF); w.Code != 404 {
				t.Fatalf("the unshared version by its digest: %d", w.Code)
			}
			mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-doc'`)
			for _, pdf := range []string{"", shared.PDF} {
				if w := rig.view(reader, pdf); w.Code != 404 {
					t.Fatalf("after revocation: %d", w.Code)
				}
			}
			admin := craftNativeVersionsMember(t, rig.pagesTransferRig, "view-admin", "Admin", "ADMIN", "")
			if w := rig.view(admin, own.PDF); w.Code != 404 {
				t.Fatalf("an administrator without a grant: %d", w.Code)
			}
		})
	}
}

func TestCraftViewLeavesTheRestToTheEditor(t *testing.T) {
	rig := newViewRig(t, craftapps.Fig)
	if out := rig.state(t, rig.owner); out.State != "unsupported" {
		t.Fatalf("a design: %+v", out)
	}
	rig = newViewRig(t, craftapps.CAD)
	rig.fail = fmt.Errorf("%w: cut off", cadcraft.ErrPlotIncomplete)
	rig.state(t, rig.owner)
	rig.work(t)
	if out := rig.state(t, rig.owner); out.State != "unsupported" || out.PDF != "" {
		t.Fatalf("a drawing that cannot be plotted whole: %+v", out)
	}
	rig = newViewRig(t, craftapps.CAD)
	rig.plots.engine = func() craftengine.Engine { return nil }
	if out := rig.state(t, rig.owner); out.State != "unsupported" {
		t.Fatalf("without the application: %+v", out)
	}
}

func TestDrawingsKeepOnlyTheVersionsPeopleSee(t *testing.T) {
	rig := newViewRig(t, craftapps.CAD)
	rig.state(t, rig.owner)
	rig.work(t)
	key := artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-doc"}
	store := artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: craftapps.CAD})
	if _, err := store.Apply(t.Context(), key, artifacts.VersionRequest{BaseVersion: 2, EntryPoint: "document.dxf",
		Files: map[string]artifacts.VersionFile{"document.dxf": {Content: previewTestPNG(t, 50), MediaType: "image/vnd.dxf"}}}, rig.allow); err != nil {
		t.Fatal(err)
	}
	if out := rig.state(t, rig.owner); out.State != "pending" || out.Version != "3" {
		t.Fatalf("a new version: %+v", out)
	}
	rig.work(t)
	if n := rig.rows(t); n != 1 {
		t.Fatalf("%d plots after the third version", n)
	}
	if err := rig.plots.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if out := rig.state(t, rig.owner); out.State != "ready" || rig.rows(t) != 1 {
		t.Fatalf("after a sweep: %+v", out)
	}
	mustExec(t, rig.db, `DELETE FROM artifact_version_heads WHERE page_id='native-doc'`)
	if err := rig.plots.sweep(t.Context()); err != nil || rig.rows(t) != 0 {
		t.Fatalf("plots nobody sees: %d %v", rig.rows(t), err)
	}
}
