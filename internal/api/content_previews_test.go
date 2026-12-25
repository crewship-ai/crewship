package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type contentPreviewRig struct {
	*pagesTransferRig
	d     *craftNativeDocumentsHTTP
	owner context.Context
}

// newContentPreviewRig has a Sheet with version 1 shared and version 2 not.
func newContentPreviewRig(t *testing.T) contentPreviewRig {
	t.Helper()
	f, h, owner := craftNativeHTTPFixture(t)
	mustExec(t, f.db, `DELETE FROM craft_native_documents WHERE page_id='native-page'`)
	mustExec(t, f.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('native-page',?,'gridcraft',?,?,?)`, f.wsID, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
	d := newCraftNativeDocumentsHTTP(h, nil)
	d.previews = newContentPreviews(f.db, newTestLogger(), nil)
	rig := contentPreviewRig{f, d, owner}
	rig.save(t, 0, contentPreviewBook(t, "shared"))
	store := artifacts.NewVersionStore(f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	if err := store.Share(t.Context(), artifacts.VersionKey{WorkspaceID: f.wsID, PageID: "native-page"}, 1, 1, rig.allow); err != nil {
		t.Fatal(err)
	}
	rig.save(t, 1, contentPreviewBook(t, "private"))
	return rig
}

func contentPreviewBook(t *testing.T, text string) []byte {
	return migrationTestWorkbook(t, `<row r="1"><c r="A1" t="inlineStr"><is><t>`+text+`</t></is></c></row>`)
}

func (rig contentPreviewRig) allow(context.Context, *sql.Tx) (string, error) {
	return "user:" + rig.userID, nil
}

func (rig contentPreviewRig) save(t *testing.T, base int64, content []byte) {
	t.Helper()
	store := artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	if _, err := store.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, artifacts.VersionRequest{BaseVersion: base, EntryPoint: "workbook.xlsx",
		Files: map[string]artifacts.VersionFile{"workbook.xlsx": {Content: content, MediaType: mooring.WorkbookMediaTypeXLSX}}}, rig.allow); err != nil {
		t.Fatal(err)
	}
}

func (rig contentPreviewRig) raw(ctx context.Context) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-page/preview", nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-page")
	w := httptest.NewRecorder()
	rig.d.contentPreview(w, r)
	return w
}

func (rig contentPreviewRig) get(t *testing.T, ctx context.Context) (int, contentPreviewResponse) {
	t.Helper()
	w := rig.raw(ctx)
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control %q", got)
	}
	var out contentPreviewResponse
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	} else if strings.TrimSpace(w.Body.String()) != `{"error":"page not found"}` {
		t.Fatalf("a refusal says more than 404: %d %s", w.Code, w.Body)
	}
	return w.Code, out
}

// work does what the worker does with everything asked for so far.
func (rig contentPreviewRig) work(t *testing.T) {
	t.Helper()
	p := rig.d.previews
	for len(p.edited) > 0 {
		if err := p.admitEdited(t.Context(), <-p.edited); err != nil {
			t.Fatal(err)
		}
	}
	for len(p.queue) > 0 {
		if err := p.admit(t.Context(), <-p.queue); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (rig contentPreviewRig) ready(t *testing.T, ctx context.Context, version, text string) {
	t.Helper()
	code, out := rig.get(t, ctx)
	if code != 200 || out.State != "pending" || out.Version != version || out.RetryAfterMS == 0 || out.Body != nil {
		t.Fatalf("first request: %d %+v", code, out)
	}
	rig.work(t)
	code, out = rig.get(t, ctx)
	if code != 200 || out.State != "ready" || out.Kind != "sheet" || out.Version != version || out.Renderer != "sheet/2" || out.RetryAfterMS != 0 || !strings.Contains(string(out.Body), `"`+text+`"`) {
		t.Fatalf("prepared: %d %+v %s", code, out, out.Body)
	}
}

func (rig contentPreviewRig) row(t *testing.T) (state, reason string, attempts int) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT state,reason,attempts FROM content_previews`).Scan(&state, &reason, &attempts); err != nil {
		t.Fatal(err)
	}
	return
}

func TestContentPreviewFollowsTheReadersVersion(t *testing.T) {
	rig := newContentPreviewRig(t)
	rig.ready(t, rig.owner, "2", "private")
	for _, level := range []string{"read", "comment"} {
		reader := craftNativePreviewPeer(t, rig.pagesTransferRig, level)
		if level == "read" {
			rig.ready(t, reader, "1", "shared")
		}
		if code, out := rig.get(t, reader); code != 200 || out.Version != "1" || !strings.Contains(string(out.Body), "shared") {
			t.Fatalf("%s: %d %+v", level, code, out)
		}
		// The prepared data is still there; the right to it is not.
		mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id=?`, UserFromContext(reader).ID)
		if code, _ := rig.get(t, reader); code != 404 {
			t.Fatalf("%s after revocation: %d", level, code)
		}
	}
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "write")
	if code, out := rig.get(t, reader); code != 200 || out.Version != "2" {
		t.Fatalf("editor: %d %+v", code, out)
	}
	mustExec(t, rig.db, `UPDATE user_sessions SET revoked_at='2026-10-28T00:00:00Z' WHERE user_id=?`, UserFromContext(reader).ID)
	if code, _ := rig.get(t, reader); code != 404 {
		t.Fatalf("revoked session: %d", code)
	}
}

// While the preview of a new version is made, its reader may ask for the last known look.
func TestContentPreviewLastKnownLook(t *testing.T) {
	rig := newContentPreviewRig(t)
	craftNativeEnableVersionHistory(t, rig.db, true)
	last := func(ctx context.Context) (int, contentPreviewResponse) {
		t.Helper()
		return rig.last(ctx, "")
	}
	if _, out := last(rig.owner); out.State != "pending" || out.Last != nil {
		t.Fatalf("nothing was prepared yet: %+v", out)
	}
	rig.ready(t, rig.owner, "2", "private")
	rig.save(t, 2, contentPreviewBook(t, "third"))
	rig.save(t, 3, contentPreviewBook(t, "fourth"))
	code, out := last(rig.owner)
	if code != 200 || out.State != "pending" || out.Version != "4" || out.Body != nil || out.Last == nil || out.Last.Version != "2" || !strings.Contains(string(out.Last.Body), "private") {
		t.Fatalf("%d %+v", code, out)
	}
	if _, out := rig.get(t, rig.owner); out.State != "pending" || out.Last != nil {
		t.Fatalf("a card did not ask for it: %+v", out)
	}
	// The one who holds it hears that they may keep it, and gets another one whole.
	if _, out := rig.last(rig.owner, "2"); out.Last == nil || out.Last.Version != "2" || out.Last.Body != nil {
		t.Fatalf("held: %+v", out.Last)
	}
	if _, out := rig.last(rig.owner, "1"); out.Last == nil || out.Last.Version != "2" || out.Last.Body == nil {
		t.Fatalf("another one held: %+v", out.Last)
	}
	// Without version history there is no earlier look either.
	craftNativeEnableVersionHistory(t, rig.db, false)
	for _, held := range []string{"", "2"} {
		if _, out := rig.last(rig.owner, held); out.State != "pending" || out.Last != nil {
			t.Fatalf("history is off: %+v", out.Last)
		}
	}
	craftNativeEnableVersionHistory(t, rig.db, true)
	// Whoever sees only the shared version learns of no other one, prepared or not.
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=3 WHERE page_id='native-page'`)
	for _, level := range []string{"read", "comment"} {
		reader := craftNativePreviewPeer(t, rig.pagesTransferRig, level)
		if code, out := last(reader); code != 200 || out.State != "pending" || out.Version != "3" || out.Last != nil {
			t.Fatalf("%s: %d %+v", level, code, out)
		}
	}
	// Nobody else gets anything: no right to the page, only an administrator's
	// right, or no sign-in at all, as behind a client's link.
	for name, ctx := range map[string]context.Context{
		"member": craftNativeVersionsMember(t, rig.pagesTransferRig, "last-member", "Member", "MEMBER", ""),
		"admin":  craftNativeVersionsMember(t, rig.pagesTransferRig, "last-admin", "Admin", "ADMIN", ""),
		"nobody": context.WithValue(t.Context(), ctxWorkspaceID, rig.wsID),
	} {
		if code, out := last(ctx); code != 404 || out.Last != nil {
			t.Fatalf("%s: %d %+v", name, code, out)
		}
	}
	rig.work(t)
	if _, out := last(rig.owner); out.State != "ready" || out.Last != nil || !strings.Contains(string(out.Body), "fourth") {
		t.Fatalf("prepared: %+v", out)
	}
	// The right to it goes with the session.
	rig.save(t, 4, contentPreviewBook(t, "fifth"))
	if _, out := last(rig.owner); out.Last == nil || out.Last.Version != "4" {
		t.Fatalf("the newest earlier one: %+v", out)
	}
	mustExec(t, rig.db, `UPDATE user_sessions SET revoked_at='2026-10-28T00:00:00Z' WHERE user_id=?`, rig.userID)
	if code, out := last(rig.owner); code != 404 || out.Last != nil {
		t.Fatalf("revoked session: %d %+v", code, out)
	}
}

func (rig contentPreviewRig) last(ctx context.Context, held string) (int, contentPreviewResponse) {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-page/preview?last=1&held="+held, nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-page")
	w := httptest.NewRecorder()
	rig.d.contentPreview(w, r)
	var out contentPreviewResponse
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// An editor whose right is narrowed to the shared version while they wait keeps
// a 200, but no longer the look of a version they may not read.
func TestContentPreviewLastKnownLookEndsWithTheRightToHistory(t *testing.T) {
	rig := newContentPreviewRig(t)
	craftNativeEnableVersionHistory(t, rig.db, true)
	rig.ready(t, rig.owner, "2", "private")
	rig.save(t, 2, contentPreviewBook(t, "third"))
	editor := craftNativePreviewPeer(t, rig.pagesTransferRig, "write")
	for _, held := range []string{"", "2"} {
		if code, out := rig.last(editor, held); code != 200 || out.State != "pending" || out.Last == nil || out.Last.Version != "2" {
			t.Fatalf("editor: %d %+v", code, out)
		}
	}
	mustExec(t, rig.db, `UPDATE page_grants SET level='read' WHERE page_id='native-page' AND subject_id=?`, UserFromContext(editor).ID)
	if code, out := rig.last(editor, "2"); code != 200 || out.State != "pending" || out.Version != "1" || out.Last != nil {
		t.Fatalf("narrowed: %d %+v", code, out)
	}
}

// A document for chosen people only gives its earlier look to nobody else, and
// a guest is refused before the page is read.
func TestContentPreviewLastKnownLookOfAPrivateDocument(t *testing.T) {
	rig := newContentPreviewRig(t)
	craftNativeEnableVersionHistory(t, rig.db, true)
	rig.ready(t, rig.owner, "2", "private")
	rig.save(t, 2, contentPreviewBook(t, "third"))
	mustExec(t, rig.db, `UPDATE pages SET private_audience=1 WHERE id='native-page'`)
	if code, out := rig.last(rig.owner, ""); code != 200 || out.Last == nil {
		t.Fatalf("owner: %d %+v", code, out)
	}
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
	if code, out := rig.last(reader, "2"); code != 200 && code != 404 || out.Last != nil {
		t.Fatalf("reader: %d %+v", code, out)
	}
	for name, ctx := range map[string]context.Context{
		"member": craftNativeVersionsMember(t, rig.pagesTransferRig, "private-member", "Member", "MEMBER", ""),
		"admin":  craftNativeVersionsMember(t, rig.pagesTransferRig, "private-admin", "Admin", "ADMIN", ""),
	} {
		if code, out := rig.last(ctx, "2"); code != 404 || out.Last != nil {
			t.Fatalf("%s: %d %+v", name, code, out)
		}
	}
	mustExec(t, rig.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id=?`, UserFromContext(reader).ID)
	if code, out := rig.last(reader, "2"); code != http.StatusNotFound || out.Last != nil {
		t.Fatalf("guest: %d %+v", code, out)
	}
}

func TestContentPreviewLastKnownLookRequiresMatchingDigest(t *testing.T) {
	rig := newContentPreviewRig(t)
	craftNativeEnableVersionHistory(t, rig.db, true)
	rig.ready(t, rig.owner, "2", "private")
	rig.save(t, 2, contentPreviewBook(t, "third"))
	if code, out := rig.last(rig.owner, ""); code != 200 || out.Last == nil || out.Last.Version != "2" {
		t.Fatalf("expected the prepared preview: %d %+v", code, out)
	}
	// SQLite reads the exact "hash" key. Go also accepts a later "Hash"
	// field, so this manifest makes the two document lookups disagree.
	mustExec(t, rig.db, `UPDATE artifact_versions SET manifest_json=json_set(manifest_json,
		'$.files."workbook.xlsx".Hash', ?) WHERE page_id='native-page' AND version=2`, strings.Repeat("a", 64))
	for _, held := range []string{"", "2"} {
		if code, out := rig.last(rig.owner, held); code != 200 || out.State != "pending" || out.Last != nil {
			t.Errorf("mismatched digest with held=%q: %d %+v", held, code, out)
		}
	}
}

// With many versions and no preview of any, the read stays short: it goes
// through both primary keys and never through every preview.
func TestContentPreviewLastKnownLookReadsByKey(t *testing.T) {
	rig := newContentPreviewRig(t)
	mustExec(t, rig.db, `WITH RECURSIVE n(i) AS (SELECT 3 UNION ALL SELECT i+1 FROM n WHERE i<5000)
		INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at)
		SELECT workspace_id,page_id,i,replace(manifest_json,json_extract(manifest_json,'$.files."workbook.xlsx".hash'),printf('%064x',i)),actor,created_at FROM artifact_versions,n WHERE page_id='native-page' AND version=2`)
	mustExec(t, rig.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
		INSERT INTO content_previews(workspace_id,source_sha256,renderer,page_id,state,body,created_at,updated_at)
		SELECT ?,printf('%064x',i+1000000),'sheet/2','native-page','ready','{}','2026-12-25','2026-12-25' FROM n`, rig.wsID)
	args := []any{rig.wsID, "native-page", 5000, 5000 - contentPreviewLastVersions, "sheet/2"}
	rows, err := rig.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+lastPreviewQuery, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	plan := ""
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	t.Log(plan)
	if strings.Contains(plan, "SCAN p") || !strings.Contains(plan, "source_sha256=?") || !strings.Contains(plan, "version>? AND version<?") {
		t.Fatalf("not by key:\n%s", plan)
	}
	started := time.Now()
	for range 20 {
		var version int64
		var sha, body string
		if err := rig.db.QueryRowContext(t.Context(), lastPreviewQuery, args...).Scan(&version, &sha, &body); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("version %d: %v", version, err)
		}
	}
	t.Logf("no match, 5000 versions and 5000 previews: %v each", time.Since(started)/20)
}

// Many saves make one preview, once the person stops editing.
func TestContentPreviewIsMadeWhenEditingEnds(t *testing.T) {
	rig := newContentPreviewRig(t)
	m := rig.d.human
	token, _ := craftNativeIssued(t, m, rig.owner)
	if w := craftNativeLeaseCall(m, rig.owner, token, "native-page", "acquire", `{}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	rig.save(t, 2, contentPreviewBook(t, "third"))
	rig.save(t, 3, contentPreviewBook(t, "fourth"))
	if n := len(rig.d.previews.queue) + len(rig.d.previews.edited); n != 0 {
		t.Fatalf("a save asked for %d previews", n)
	}
	// The one who releases is gone right after; the work is the worker's.
	leaving, gone := context.WithCancel(rig.owner)
	w := craftNativeLeaseCall(m, leaving, token, "native-page", "release", `{"generation":"1"}`)
	gone()
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if n := len(rig.d.previews.edited); n != 1 {
		t.Fatalf("the end of editing asked for %d previews", n)
	}
	// A full list keeps nobody waiting.
	for range contentPreviewQueue + 1 {
		rig.d.previews.editingEnded(mooring.EditLeaseScope{WorkspaceID: rig.wsID, ArtifactID: "native-page"}, craftapps.Sheet)
	}
	rig.work(t)
	if code, out := rig.get(t, rig.owner); code != 200 || out.State != "ready" || out.Version != "4" || !strings.Contains(string(out.Body), "fourth") {
		t.Fatalf("%d %+v", code, out)
	}
}

func TestContentPreviewWithoutASharedVersion(t *testing.T) {
	rig := newContentPreviewRig(t)
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id='native-page'`)
	if code, _ := rig.get(t, craftNativePreviewPeer(t, rig.pagesTransferRig, "read")); code != 404 {
		t.Fatalf("a reader learned of an unshared version: %d", code)
	}
}

func TestContentPreviewNeverUsesTheAdministratorsRight(t *testing.T) {
	rig := newContentPreviewRig(t)
	rig.ready(t, rig.owner, "2", "private")
	audits := func() (n int) {
		t.Helper()
		if err := rig.db.QueryRow(`SELECT count(*) FROM audit_logs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := audits()
	admin := craftNativeVersionsMember(t, rig.pagesTransferRig, "preview-admin", "Admin", "ADMIN", "")
	member := craftNativeVersionsMember(t, rig.pagesTransferRig, "preview-member", "Member", "MEMBER", "")
	for private := range 2 {
		mustExec(t, rig.db, `UPDATE pages SET private_audience=? WHERE id='native-page'`, private)
		for name, ctx := range map[string]context.Context{"admin": admin, "member": member} {
			if code, _ := rig.get(t, ctx); code != 404 {
				t.Fatalf("%s, private %d: %d", name, private, code)
			}
		}
	}
	mustExec(t, rig.db, `UPDATE pages SET private_audience=0 WHERE id='native-page'`)
	// Named by a grant, an administrator sees what any reader does.
	mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-page','user','preview-admin','read',?)`, rig.userID)
	rig.ready(t, admin, "1", "shared")
	if after := audits(); after != before {
		t.Fatalf("previews wrote %d audit rows", after-before)
	}
}

func TestContentPreviewIsClosedToGuests(t *testing.T) {
	f := newRestrictedRouteFixture(t)
	if passed, code := f.restrictedDecision(t, f.user, "GET /api/v1/pages/{slug}/preview", "rt-a"); passed || code != 404 {
		t.Fatalf("guest: passed %v, %d", passed, code)
	}
}

// A gallery asks once per card, so the read must not wait for a save.
func TestContentPreviewReadsWhileAnotherWriterHoldsTheLock(t *testing.T) {
	rig := newContentPreviewRig(t)
	writer, err := rig.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(t.Context(), `UPDATE document_writer_fence SET seq=seq WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(rig.owner, 5*time.Second)
	defer cancel()
	if code, out := rig.get(t, ctx); code != 200 || out.State != "pending" {
		t.Fatalf("%d %+v", code, out)
	}
}

func TestContentPreviewFailuresAreFinal(t *testing.T) {
	for name, tc := range map[string]struct {
		content       []byte
		render        func(context.Context, []byte) ([]byte, error)
		state, reason string
	}{
		"bad file": {content: []byte("PK, but no workbook in this file"), state: "failed", reason: "invalid"},
		"empty":    {content: migrationTestWorkbook(t, ""), state: "unsupported", reason: "content"},
		"panic":    {content: contentPreviewBook(t, "x"), render: func(context.Context, []byte) ([]byte, error) { panic("decoder") }, state: "failed", reason: "invalid"},
		"limit":    {content: contentPreviewBook(t, "x"), render: func(context.Context, []byte) ([]byte, error) { return nil, contentpreview.ErrTooLarge }, state: "unsupported", reason: "too_large"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newContentPreviewRig(t)
			rig.save(t, 2, tc.content)
			if tc.render != nil {
				rig.d.previews.maker("sheet").render = tc.render
			}
			rig.get(t, rig.owner)
			rig.work(t)
			if state, reason, attempts := rig.row(t); state != tc.state || reason != tc.reason || attempts != 1 {
				t.Fatalf("%s %s after %d attempts", state, reason, attempts)
			}
			if code, out := rig.get(t, rig.owner); code != 200 || out.State != tc.state || out.Body != nil || len(rig.d.previews.queue) != 0 {
				t.Fatalf("%d %+v", code, out)
			}
		})
	}
}

func TestContentPreviewRetriesAreBounded(t *testing.T) {
	rig := newContentPreviewRig(t)
	p := rig.d.previews
	sheet := p.maker("sheet")
	sheet.timeout = 20 * time.Millisecond
	sheet.render = func(ctx context.Context, _ []byte) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
	rig.get(t, rig.owner)
	for attempt := 1; attempt <= contentPreviewAttempts; attempt++ {
		rig.work(t) // a second look within the minute does nothing
		rig.work(t)
		state, reason, attempts := rig.row(t)
		if last := attempt == contentPreviewAttempts; attempts != attempt || last != (state == "failed") || last && reason != "timeout" {
			t.Fatalf("attempt %d: %s %s %d", attempt, state, reason, attempts)
		}
		mustExec(t, rig.db, `UPDATE content_previews SET updated_at='2026-01-01T00:00:00.000Z'`)
	}
}

func TestContentPreviewWorkerContinuesAfterARestart(t *testing.T) {
	rig := newContentPreviewRig(t)
	rig.get(t, rig.owner)
	if err := rig.d.previews.admit(t.Context(), <-rig.d.previews.queue); err != nil {
		t.Fatal(err)
	}
	// The process ended during the first attempt; a new one starts.
	mustExec(t, rig.db, `UPDATE content_previews SET attempts=1,updated_at=?`, tsformat.Format(time.Now().Add(-time.Hour)))
	rig.d.previews = newContentPreviews(rig.db, newTestLogger(), nil)
	ctx, stop := context.WithCancel(t.Context())
	(&Router{craftNativeDocuments: rig.d}).StartContentPreviews(ctx)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, out := rig.get(t, rig.owner); out.State == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a pending preview was not continued")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if !waitForBackgroundWork(20 * time.Second) {
		t.Fatal("the worker did not stop")
	}

	// An input that ended the process each time is given up.
	mustExec(t, rig.db, `UPDATE content_previews SET state='pending',body='',attempts=?,updated_at=?`, contentPreviewAttempts, tsformat.Format(time.Now().Add(-time.Hour)))
	rig.work(t)
	if state, reason, attempts := rig.row(t); state != "failed" || reason != "attempts" || attempts != contentPreviewAttempts {
		t.Fatalf("%s %s %d", state, reason, attempts)
	}
	// For good: it may end the process again.
	mustExec(t, rig.db, `UPDATE content_previews SET updated_at=?`, tsformat.Format(time.Now().Add(-2*contentPreviewSlow)))
	if _, out := rig.get(t, rig.owner); out.State != "failed" || len(rig.d.previews.queue) != 0 {
		t.Fatalf("%+v, %d queued", out, len(rig.d.previews.queue))
	}
}

func TestContentPreviewQueuesEachSourceOnce(t *testing.T) {
	rig := newContentPreviewRig(t)
	p := rig.d.previews
	for range 3 {
		if code, out := rig.get(t, rig.owner); code != 200 || out.State != "pending" {
			t.Fatalf("%d %+v", code, out)
		}
	}
	if len(p.queue) != 1 {
		t.Fatalf("%d queued", len(p.queue))
	}
	// A request that found the queue full is not remembered as waiting, and
	// neither is one the worker has admitted.
	p.queue = make(chan contentPreviewSource, 1)
	first, second := contentPreviewSource{"w", "p", "1", "sheet/2"}, contentPreviewSource{"w", "p", "2", "sheet/2"}
	p.request(first)
	p.request(second)
	if err := p.admit(t.Context(), <-p.queue); err != nil {
		t.Fatal(err)
	}
	for _, s := range []contentPreviewSource{second, first} {
		p.request(s)
		if len(p.queue) != 1 {
			t.Fatalf("%+v was not queued again", s)
		}
		if err := p.admit(t.Context(), <-p.queue); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContentPreviewSweep(t *testing.T) {
	rig := newContentPreviewRig(t)
	rig.ready(t, rig.owner, "2", "private")
	if err := rig.d.previews.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := rig.row(t); state != "ready" {
		t.Fatal(state)
	}
	mustExec(t, rig.db, `UPDATE content_previews SET renderer='sheet/0'`)
	if err := rig.d.previews.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := rig.db.QueryRow(`SELECT count(*) FROM content_previews`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows, %v", rows, err)
	}
}

func TestContentPreviewSwitchedOff(t *testing.T) {
	t.Setenv(contentPreviewsSwitch, "0")
	rig := newContentPreviewRig(t)
	if code, out := rig.get(t, rig.owner); code != 200 || out.State != "unsupported" || out.Kind != "sheet" || len(rig.d.previews.queue) != 0 {
		t.Fatalf("%d %+v", code, out)
	}
}

func TestContentPreviewOfOtherKinds(t *testing.T) {
	rig := newContentPreviewRig(t)
	rig.seedPage(t, "plain-page", "plain-page", "Plain", rig.userID, "")
	call := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/plain-page/preview", nil).WithContext(ctx)
		r.SetPathValue("slug", "plain-page")
		w := httptest.NewRecorder()
		rig.d.contentPreview(w, r)
		return w
	}
	if w := call(rig.owner); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"state":"unsupported","kind":"dashboard","version":""}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := call(craftNativeVersionsMember(t, rig.pagesTransferRig, "plain-admin", "Admin", "ADMIN", "")); w.Code != 404 {
		t.Fatalf("administrator: %d %s", w.Code, w.Body)
	}
}

// A document that runs out of time is tried again after an hour, and when that
// ends the same way, after a day.
func TestContentPreviewWaitsLongerForASlowDocument(t *testing.T) {
	rig := newContentPreviewRig(t)
	sheet := rig.d.previews.maker("sheet")
	works := sheet.render
	sheet.timeout = 20 * time.Millisecond
	sheet.render = func(ctx context.Context, _ []byte) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
	asked := func(after time.Duration) bool {
		t.Helper()
		mustExec(t, rig.db, `UPDATE content_previews SET updated_at=?`, tsformat.Format(time.Now().Add(-after)))
		_, out := rig.get(t, rig.owner)
		return out.State == "pending"
	}
	rig.get(t, rig.owner)
	for round, want := range []string{"timeout", "slow", "slow"} {
		for range contentPreviewAttempts {
			rig.work(t)
			mustExec(t, rig.db, `UPDATE content_previews SET updated_at=? WHERE state='pending'`, tsformat.Format(time.Now().Add(-2*contentPreviewRetry)))
		}
		if state, reason, _ := rig.row(t); state != "failed" || reason != want {
			t.Fatalf("round %d: %s %s", round, state, reason)
		}
		if hour := asked(contentPreviewAgain + time.Minute); hour != (want == "timeout") {
			t.Fatalf("round %d, after an hour: %v", round, hour)
		}
		if want == "slow" && !asked(contentPreviewSlow+time.Minute) {
			t.Fatalf("round %d: not after a day", round)
		}
	}
	sheet.render, sheet.timeout = works, contentPreviewJobTimeout
	rig.work(t)
	if state, reason, _ := rig.row(t); state != "ready" || reason != "" {
		t.Fatalf("%s %s", state, reason)
	}
}
