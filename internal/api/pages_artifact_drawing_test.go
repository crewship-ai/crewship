package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const drawingURL = "/api/v1/pages/matrix/artifact/drawing"

type stubCAD struct{ digest string }

func (stubCAD) Application() string    { return "cadcraft" }
func (stubCAD) Runtime() string        { return craftengine.RuntimeWASM }
func (e stubCAD) SHA256() string       { return e.digest }
func (stubCAD) Root(dir string) string { return dir }
func (stubCAD) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	return errors.New("not in this test")
}

// drawingRig has version 4 shared with plan.dxf, and version 5 with another
// plan.dxf that only the owner and editors see.
type drawingRig struct {
	*rbacMatrix
	src    *artifactSourceStub
	p      *artifactDrawings
	engine craftengine.Engine
	plots  int
	plot   func([]byte) (cadcraft.Plotted, error)
}

func newDrawingRig(t *testing.T) *drawingRig {
	t.Helper()
	m, src := filesMatrix(t)
	src.files["fcrew:shared/one.dxf"], src.files["fcrew:shared/two.dxf"] = "drawing one", "drawing two"
	rig := &drawingRig{rbacMatrix: m, src: src, engine: stubCAD{strings.Repeat("a", 64)}}
	rig.plot = func(dxf []byte) (cadcraft.Plotted, error) {
		return cadcraft.Plotted{PDF: []byte("%PDF of " + string(dxf)), Pages: 2, Missing: map[string]int{cadcraft.MissingImage: 1}, Unchecked: 3}, nil
	}
	rig.p = newArtifactDrawings(m.f.r.pages, func() craftengine.Engine { return rig.engine })
	rig.p.plot = func(_ context.Context, _ craftengine.Engine, dxf []byte) (cadcraft.Plotted, error) {
		rig.plots++
		return rig.plot(dxf)
	}
	m.f.r.pages.drawings = rig.p
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(3, "fcrew", "plan.dxf", "shared/one.dxf")), 200, "v4")
	wantCode(t, m.do("author", "POST", "/api/v1/pages/matrix/artifact/share", `{"base_version":4,"version":4}`), 200, "share v4")
	wantCode(t, m.do("author", "POST", artifactFilesURL, filesAddBody(4, "fcrew", "plan.dxf", "shared/two.dxf")), 200, "v5")
	return rig
}

func (rig *drawingRig) get(t *testing.T, user, query string) (out artifactDrawingResponse) {
	t.Helper()
	rr := rig.do(user, "GET", drawingURL+"?path=plan.dxf"+query, "")
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: %d %s", user, query, rr.Code, rr.Body)
	}
	return out
}

// work does what the worker does with everything asked for so far.
func (rig *drawingRig) work(t *testing.T) {
	t.Helper()
	for len(rig.p.queue) > 0 {
		if err := rig.p.admit(t.Context(), <-rig.p.queue); err != nil {
			t.Fatal(err)
		}
	}
	if err := rig.p.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (rig *drawingRig) count(t *testing.T, where string) (n int) {
	t.Helper()
	if err := rig.f.db.QueryRow(`SELECT count(*) FROM artifact_drawings WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// later makes everything recorded so far an hour older.
func (rig *drawingRig) later(t *testing.T) {
	t.Helper()
	mustExec(t, rig.f.db, `UPDATE artifact_drawings SET updated_at=?`, tsformat.Format(time.Now().Add(-2*artifactDrawingSweep)))
}

func TestArtifactDrawingFollowsTheVersionTheReaderMaySee(t *testing.T) {
	rig := newDrawingRig(t)
	for _, reader := range []string{"guest", "reader", "commenter"} {
		if got := rig.get(t, reader, ""); got.State != "pending" || got.Version != 4 || got.RetryAfterMS == 0 {
			t.Fatalf("%s: %+v", reader, got)
		}
	}
	if len(rig.p.queue) != 1 || rig.plots != 0 {
		t.Fatalf("three requests queued %d and plotted %d", len(rig.p.queue), rig.plots)
	}
	rig.get(t, "author", "")
	rig.work(t)
	newest, shared := rig.get(t, "author", ""), rig.get(t, "guest", "")
	if newest.State != "ready" || newest.Version != 5 || shared.State != "ready" || shared.Version != 4 || shared.PDF.Pages != 2 || shared.Missing["image"] != 1 || newest.Unchecked != 3 || shared.Unchecked != 0 || newest.PDF.SHA256 == shared.PDF.SHA256 {
		t.Fatalf("%+v\n%+v", newest, shared)
	}
	rr := rig.do("guest", "GET", drawingURL+"?path=plan.dxf&pdf="+shared.PDF.SHA256, "")
	h := rr.Header()
	if rr.Code != 200 || rr.Body.String() != "%PDF of drawing one" || h.Get("Content-Type") != "application/pdf" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "private, no-cache" ||
		h.Get("ETag") != `"`+shared.PDF.SHA256+`"` || !strings.Contains(h.Get("Content-Disposition"), "plan.pdf") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("%d %v %s", rr.Code, h, rr.Body)
	}
	for _, reader := range []string{"guest", "reader", "commenter"} {
		for _, query := range []string{"&version=5", "&version=3", "&pdf=" + newest.PDF.SHA256, "&version=5&pdf=" + newest.PDF.SHA256, "&pdf=" + strings.Repeat("0", 64)} {
			wantCode(t, rig.do(reader, "GET", drawingURL+"?path=plan.dxf"+query, ""), 404, reader+query)
		}
	}
	wantCode(t, rig.do("author", "GET", drawingURL+"?path=other.dxf", ""), 404, "not attached")
	wantCode(t, rig.do("author", "GET", drawingURL+"?path=plan.pdf", ""), 400, "not a drawing")
	wantCode(t, rig.do("bystander", "GET", drawingURL+"?path=plan.dxf", ""), 404, "unshared guest")
	mustExec(t, rig.f.db, `DELETE FROM page_grants WHERE page_id=? AND subject_id='guest'`, rig.page)
	for _, query := range []string{"", "&pdf=" + shared.PDF.SHA256} {
		if rr := rig.do("guest", "GET", drawingURL+"?path=plan.dxf"+query, ""); rr.Code != 404 && rr.Code != 403 {
			t.Errorf("a revoked guest still reads %q: %d", query, rr.Code)
		}
	}
}

// What somebody saw and approved stays when the server gets another renderer.
func TestArtifactDrawingStaysWhenTheRendererChanges(t *testing.T) {
	rig := newDrawingRig(t)
	rig.get(t, "guest", "")
	rig.work(t)
	first := rig.get(t, "guest", "")
	rig.engine = stubCAD{strings.Repeat("b", 64)}
	rig.plot = func([]byte) (cadcraft.Plotted, error) {
		return cadcraft.Plotted{PDF: []byte("%PDF new"), Pages: 1}, nil
	}
	if err := rig.p.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	again := rig.get(t, "guest", "")
	rig.work(t)
	if again.State != "ready" || again.PDF.SHA256 != first.PDF.SHA256 || rig.plots != 1 {
		t.Fatalf("%+v after %+v, %d plots", again, first, rig.plots)
	}
	// Without any engine the finished PDF is still there, and nothing else.
	rig.engine = nil
	if got := rig.get(t, "guest", ""); got.State != "ready" {
		t.Fatalf("%+v", got)
	}
	if got := rig.get(t, "author", ""); got.State != "unavailable" || len(rig.p.queue) != 0 {
		t.Fatalf("%+v", got)
	}
	k := artifacts.VersionKey{WorkspaceID: rbacWS, PageID: rig.page}
	for _, digest := range []string{"", first.PDF.SHA256} {
		ready, err := readyArtifactDrawing(t.Context(), rig.f.db, k, 4, "plan.dxf", digest)
		if err != nil || string(ready.Body) != "%PDF of drawing one" || ready.SHA256 != first.PDF.SHA256 || ready.Missing["image"] != 1 {
			t.Fatalf("%q: %+v %v", digest, ready, err)
		}
	}
	for _, c := range []struct {
		version      int64
		file, digest string
	}{{5, "plan.dxf", ""}, {4, "other.dxf", ""}, {4, "plan.dxf", strings.Repeat("0", 64)}} {
		if _, err := readyArtifactDrawing(t.Context(), rig.f.db, k, c.version, c.file, c.digest); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestArtifactDrawingSaysWhyOnlyToWhoCanChangeIt(t *testing.T) {
	for want, err := range map[string]error{
		drawingUnreadable: cadcraft.ErrPlotSource, drawingIncomplete: cadcraft.ErrPlotIncomplete, drawingDimension: &cadcraft.DimensionError{Dimensions: []cadcraft.WrongDimension{{Kind: "radius", Value: "15", Layer: "KOTY"}}}, drawingTooLarge: cadcraft.ErrPlotTooLarge,
	} {
		rig := newDrawingRig(t)
		rig.plot = func([]byte) (cadcraft.Plotted, error) { return cadcraft.Plotted{}, err }
		rig.get(t, "author", "&version=4")
		rig.work(t)
		for user, reason := range map[string]string{"author": want, "editor": want, "guest": "", "reader": "", "commenter": ""} {
			if got := rig.get(t, user, "&version=4"); got.State != "refused" || got.Reason != reason || got.PDF != nil || (len(got.Dimensions) == 1) != (reason == drawingDimension) {
				t.Errorf("%s, %s: %+v", want, user, got)
			}
		}
		rig.later(t)
		rig.get(t, "author", "&version=4")
		rig.work(t)
		if rig.plots != 1 {
			t.Errorf("%s was plotted %d times", want, rig.plots)
		}
	}
}

func TestArtifactDrawingStopsAfterThreeAttempts(t *testing.T) {
	rig := newDrawingRig(t)
	rig.plot = func([]byte) (cadcraft.Plotted, error) { panic("engine") }
	rig.get(t, "guest", "")
	for range 5 {
		rig.work(t)
		rig.later(t)
	}
	if got := rig.get(t, "author", "&version=4"); got.State != "refused" || got.Reason != drawingEngine || rig.plots != artifactDrawingAttempts {
		t.Fatalf("%+v after %d attempts", got, rig.plots)
	}

	rig = newDrawingRig(t)
	rig.p.timeout = time.Millisecond
	rig.p.plot = func(ctx context.Context, _ craftengine.Engine, _ []byte) (cadcraft.Plotted, error) {
		<-ctx.Done()
		return cadcraft.Plotted{}, ctx.Err()
	}
	rig.get(t, "guest", "")
	for range artifactDrawingAttempts {
		rig.work(t)
		rig.later(t)
	}
	if got := rig.get(t, "author", "&version=4"); got.Reason != drawingTimeout {
		t.Fatalf("%+v", got)
	}
}

// A full workspace and a lost file pass; the drawing is tried again later.
func TestArtifactDrawingComesBackWhenItCan(t *testing.T) {
	rig := newDrawingRig(t)
	rig.p.space = 25 // the PDF of one drawing has 19 bytes
	rig.get(t, "guest", "")
	rig.work(t)
	rig.get(t, "author", "")
	rig.work(t)
	if got := rig.get(t, "author", ""); got.State != "refused" || got.Reason != drawingSpace || rig.count(t, `state='ready'`) != 1 {
		t.Fatalf("%+v", got)
	}
	rig.p.space = 50
	rig.get(t, "author", "")
	if len(rig.p.queue) != 0 {
		t.Fatal("asked again at once")
	}
	rig.later(t)
	rig.get(t, "author", "")
	rig.work(t)
	if got := rig.get(t, "author", ""); got.State != "ready" {
		t.Fatalf("%+v", got)
	}

	rig = newDrawingRig(t)
	root := rig.f.r.pages.storagePath
	if err := filepath.WalkDir(root, func(name string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			err = os.Remove(name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rig.get(t, "guest", "")
	for range artifactDrawingAttempts {
		rig.work(t)
		rig.later(t)
	}
	if got := rig.get(t, "author", "&version=4"); got.Reason != drawingStorage || rig.plots != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestArtifactDrawingsGoWithTheirPage(t *testing.T) {
	rig := newDrawingRig(t)
	rig.get(t, "author", "")
	rig.get(t, "guest", "")
	rig.work(t)
	// A drawing no version holds, and a refusal of an earlier renderer.
	at := tsformat.Format(time.Now())
	for _, row := range [][2]string{{strings.Repeat("e", 64), artifactDrawingPlot + "+" + strings.Repeat("a", 64)}, {strings.Repeat("f", 64), "plot/0"}} {
		mustExec(t, rig.f.db, `INSERT INTO artifact_drawings(workspace_id,page_id,source_sha256,renderer,state,created_at,updated_at) VALUES(?,?,?,?,'refused',?,?)`, rbacWS, rig.page, row[0], row[1], at, at)
	}
	if err := rig.p.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := rig.count(t, `1`); n != 2 || rig.count(t, `state='ready'`) != 2 {
		t.Fatalf("%d rows after the sweep", n)
	}
	mustExec(t, rig.f.db, `DELETE FROM pages WHERE id=?`, rig.page)
	if n := rig.count(t, `1`); n != 0 {
		t.Fatalf("%d rows without a page", n)
	}
}

func TestArtifactDrawingPathIsNotAnAddress(t *testing.T) {
	rig := newDrawingRig(t)
	for _, name := range []string{"../plan.dxf", "/plan.dxf", "https://evil.example/plan.dxf", "plan.dxf\x00.dxf"} {
		wantCode(t, rig.do("author", "GET", drawingURL+"?path="+url.QueryEscape(name), ""), 404, name)
	}
}

// preparingCAD is an engine whose preparation ends with err.
type preparingCAD struct {
	stubCAD
	err error
}

func (e preparingCAD) Prepare(context.Context) error { return e.err }

// Without a compile cache the engine runs all the same, only slower.
func TestArtifactDrawingNeedsNoCompileCache(t *testing.T) {
	rig := newDrawingRig(t)
	rig.engine = preparingCAD{stubCAD{strings.Repeat("a", 64)}, craftengine.ErrNotCompiled}
	rig.get(t, "guest", "")
	rig.work(t)
	if got := rig.get(t, "guest", ""); got.State != "ready" || rig.plots != 1 {
		t.Fatalf("%+v after %d plots", got, rig.plots)
	}
}

// An engine that is out costs no drawing an attempt. After a while people are
// told instead of being left waiting, and once it is back the drawing is made
// without anybody asking.
func TestArtifactDrawingSaysThatTheEngineIsOut(t *testing.T) {
	works := stubCAD{strings.Repeat("a", 64)}
	for _, name := range []string{"load", "start"} {
		t.Run(name, func(t *testing.T) {
			rig := newDrawingRig(t)
			plot := rig.plot
			if name == "load" {
				rig.engine = preparingCAD{works, craftengine.ErrUnavailable}
			} else {
				rig.plot = func([]byte) (cadcraft.Plotted, error) {
					return cadcraft.Plotted{}, fmt.Errorf("%w: fork", craftengine.ErrUnavailable)
				}
			}
			tries := func(n int) {
				t.Helper()
				for range n {
					rig.p.restUntil = time.Time{}
					rig.work(t)
				}
			}
			rig.get(t, "guest", "")
			tries(2 * artifactDrawingAttempts)
			if got := rig.get(t, "author", "&version=4"); got.State != "pending" || got.RetryAfterMS == 0 || rig.count(t, `attempts=0`) != 1 {
				t.Fatalf("at first: %+v", got)
			}
			rig.p.outSince.Add(-int64(artifactDrawingOutage))
			tries(1)
			for _, user := range []string{"author", "editor"} {
				if got := rig.get(t, user, "&version=4"); got.State != "refused" || got.Reason != drawingServer || got.RetryAfterMS != 0 {
					t.Fatalf("%s, after a while: %+v", user, got)
				}
			}
			// A reader goes on asking, so the drawing shows when it is made.
			for _, user := range []string{"guest", "reader", "commenter"} {
				if got := rig.get(t, user, ""); got.State != "pending" || got.Reason != "" || got.RetryAfterMS == 0 {
					t.Fatalf("%s, after a while: %+v", user, got)
				}
			}
			rig.engine, rig.plot = works, plot
			tries(1)
			if got := rig.get(t, "guest", ""); got.State != "ready" {
				t.Fatalf("once it is back: %+v", got)
			}
			// The next drawing starts with nothing against it.
			if got := rig.get(t, "author", ""); got.State != "pending" {
				t.Fatalf("another drawing: %+v", got)
			}
		})
	}
}

// When nothing waits any more, an old outage says nothing about a new drawing.
func TestArtifactDrawingForgetsAnOutage(t *testing.T) {
	rig := newDrawingRig(t)
	rig.engine = preparingCAD{stubCAD{strings.Repeat("a", 64)}, craftengine.ErrUnavailable}
	rig.get(t, "guest", "")
	rig.work(t)
	rig.p.outSince.Add(-int64(artifactDrawingOutage))
	mustExec(t, rig.f.db, `DELETE FROM artifact_drawings`)
	rig.p.restUntil = time.Time{}
	rig.work(t)
	if got := rig.get(t, "author", ""); got.State != "pending" {
		t.Fatalf("%+v", got)
	}
}

// Waiting for the previews to leave the engine is not time spent on a drawing.
func TestArtifactDrawingDoesNotCountItsWait(t *testing.T) {
	rig := newDrawingRig(t)
	rig.p.timeout = 100 * time.Millisecond
	plot := rig.p.plot
	rig.p.plot = func(ctx context.Context, e craftengine.Engine, dxf []byte) (cadcraft.Plotted, error) {
		if err := ctx.Err(); err != nil {
			return cadcraft.Plotted{}, err
		}
		return plot(ctx, e, dxf)
	}
	done, err := craftengine.Turn(t.Context(), rig.engine)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(3*rig.p.timeout, done)
	rig.get(t, "guest", "")
	rig.work(t)
	if got := rig.get(t, "guest", ""); got.State != "ready" {
		t.Fatalf("%+v", got)
	}
}
