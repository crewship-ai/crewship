package api

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

type recalculationRig struct {
	result float64 // what the engine calculates
	*pagesTransferRig
	ctx   context.Context
	d     *craftNativeDocumentsHTTP
	p     *sheetRecalculations
	scope mooring.EditLeaseScope
	calls int
	// during, when set, runs inside the calculation.
	during func(context.Context) error
	kept   bool // the engine has no result
	// unknown is the one cell the engine has no result for.
	unknown string
}

func newRecalculationRig(t *testing.T) *recalculationRig {
	t.Helper()
	f, h, ctx := craftNativeHTTPFixture(t)
	revision, engine, bundle := strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64)
	mustExec(t, f.db, `DELETE FROM craft_native_documents WHERE page_id='native-page'`)
	mustExec(t, f.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('native-page',?,'gridcraft',?,?,?)`, f.wsID, revision, engine, bundle)
	d := newCraftNativeDocumentsHTTP(h, map[string]craftNativeApplication{"gridcraft": {Store: mooring.NativeStoreConfig{
		Application: "gridcraft", EngineRevision: revision, EngineSHA256: engine, EditorBundle: bundle, Format: mooring.NativeFormatWorkbook, Validate: craftWorkbookValidate}}})
	d.profiles["gridcraft"] = CraftNativeDocumentProfile{Application: "gridcraft", Workbook: true}
	rig := &recalculationRig{result: 42, pagesTransferRig: f, ctx: ctx, d: d, scope: mooring.EditLeaseScope{WorkspaceID: f.wsID, ArtifactID: "native-page"}}
	rig.p = newSheetRecalculations(d, f.db, newTestLogger(), func(ctx context.Context, _ CraftNativeDocumentProfile, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
		rig.calls++
		if rig.during != nil {
			if err := rig.during(ctx); err != nil {
				return nil, sheetresults.Written{}, err
			}
		}
		return sheetresults.Write(file, func(_, ref string) (sheetresults.Value, bool) {
			return sheetresults.Value{Kind: sheetresults.Number, Number: rig.result}, !rig.kept && ref != rig.unknown
		})
	})
	d.recalculations, h.recalculations = rig.p, rig.p
	return rig
}

// recalculationBook has one formula with the stored result; flag asks for a
// full calculation.
func recalculationBook(t *testing.T, stored string, flag bool) []byte {
	t.Helper()
	book := migrationTestWorkbook(t, `<row r="1"><c r="A1"><v>21</v></c><c r="B1"><f>A1*2</f>`+stored+`</c></row>`)
	if !flag {
		return book
	}
	zr, err := zip.NewReader(bytes.NewReader(book), int64(len(book)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range zr.File {
		body := recalculationPart(t, book, part.Name)
		if part.Name == "xl/workbook.xml" {
			body = strings.Replace(body, "</sheets>", `</sheets><calcPr fullCalcOnLoad="1"/>`, 1)
		}
		w, err := zw.Create(part.Name)
		if err == nil {
			_, err = io.WriteString(w, body)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func recalculationPart(t *testing.T, file []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := zr.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func (rig *recalculationRig) store() *artifacts.VersionStore {
	return artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
}

func (rig *recalculationRig) allow(context.Context, *sql.Tx) (string, error) {
	return "user:" + rig.userID, nil
}

func (rig *recalculationRig) save(t *testing.T, base int64, file []byte) {
	t.Helper()
	if _, err := rig.store().Apply(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, artifacts.VersionRequest{BaseVersion: base, EntryPoint: "workbook.xlsx",
		Files: map[string]artifacts.VersionFile{"workbook.xlsx": {Content: file, MediaType: mooring.WorkbookMediaTypeXLSX}}}, rig.allow); err != nil {
		t.Fatal(err)
	}
}

func (rig *recalculationRig) head(t *testing.T) artifacts.VersionState {
	t.Helper()
	state, err := rig.store().Read(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, rig.allow)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// work does what the worker does with everything asked for so far.
func (rig *recalculationRig) work(t *testing.T) {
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

// row is what is known about the current file.
func (rig *recalculationRig) row(t *testing.T) (state, reason, cells string, attempts int) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT state,reason,cells,attempts FROM sheet_recalculations WHERE source_sha256=(SELECT b.hash`+sheetHeadFile+` AND h.page_id='native-page')`).Scan(&state, &reason, &cells, &attempts); err != nil {
		t.Fatal(err)
	}
	return
}

func (rig *recalculationRig) expect(t *testing.T, version int64, state, reason string) {
	t.Helper()
	gotState, gotReason, _, _ := rig.row(t)
	if got := rig.head(t).LatestVersion; got != version || gotState != state || gotReason != reason {
		t.Fatalf("version %d, %s %q; want %d, %s %q", got, gotState, gotReason, version, state, reason)
	}
}

func TestSheetRecalculationSavesResultsAsASystemVersion(t *testing.T) {
	for name, stored := range map[string]string{"stored as 0": "<v>0</v>", "missing": "", "empty": "<v/>", "correct": "<v>42</v>"} {
		t.Run(name, func(t *testing.T) {
			rig := newRecalculationRig(t)
			rig.save(t, 0, recalculationBook(t, stored, true))
			rig.p.request(rig.scope)
			rig.p.request(rig.scope)
			if len(rig.p.queue) != 1 {
				t.Fatalf("queue: %d", len(rig.p.queue))
			}
			rig.work(t)
			rig.expect(t, 2, "current", "")
			head := rig.head(t)
			file := head.Manifest.Files["workbook.xlsx"].Content
			if got := recalculationPart(t, file, "xl/worksheets/sheet1.xml"); !strings.Contains(got, "<f>A1*2</f><v>42</v>") {
				t.Fatal(got)
			}
			if got := recalculationPart(t, file, "xl/workbook.xml"); strings.Contains(got, "fullCalcOnLoad") {
				t.Fatal(got)
			}
			want := "Recalculated automatically (1 result changed)"
			if name == "correct" {
				want = "Recalculated automatically (0 results changed)"
			}
			if head.Manifest.Actor != mooring.RecalculationActor || head.Manifest.Message != want || head.SharedVersion != 0 {
				t.Fatalf("%q %q shared %d", head.Manifest.Actor, head.Manifest.Message, head.SharedVersion)
			}
			var user sql.NullString
			var meta string
			if err := rig.db.QueryRow(`SELECT user_id,metadata FROM audit_logs WHERE action='artifact.sheet_saved' AND entity_id='native-page'`).Scan(&user, &meta); err != nil || user.Valid || !strings.Contains(meta, `"source":"recalculation"`) {
				t.Fatalf("audit: %v %s %v", user, meta, err)
			}
			// Nothing is left to do. The replaced file stays known for the history.
			rig.p.request(rig.scope)
			rig.work(t)
			if err := rig.p.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			rig.expect(t, 2, "current", "")
			var rows int
			if err := rig.db.QueryRow(`SELECT count(*) FROM sheet_recalculations`).Scan(&rows); err != nil || rows != 2 || rig.calls != 1 {
				t.Fatalf("%d rows, %d calculations, %v", rows, rig.calls, err)
			}
		})
	}
}

func TestSheetRecalculationLeavesOtherSheetsAlone(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>41</v>", false)) // no request: the stored result counts
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "current", "")
	if rig.calls != 0 {
		t.Fatal("calculated without need")
	}

	// A formula without a result is filled in; there is no request to remove.
	rig.save(t, 1, recalculationBook(t, "", false))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 3, "current", "")
}

func TestSheetRecalculationWithoutAResultSavesNothing(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.kept = true
	rig.save(t, 0, recalculationBook(t, "<v>7</v>", true))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "incomplete", "functions")
	if _, _, cells, _ := rig.row(t); cells != `["Sheet1!B1"]` {
		t.Fatalf("cells %s", cells)
	}
}

func TestSheetRecalculationSavesWhatItCould(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.unknown = "B1"
	rig.save(t, 0, recalculationBook(t, `<v>7</v></c><c r="C1"><f>A1*2</f><v>0</v>`, true))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	file := rig.head(t).Manifest.Files["workbook.xlsx"].Content
	if got := recalculationPart(t, file, "xl/worksheets/sheet1.xml"); !strings.Contains(got, `<c r="B1"><f>A1*2</f><v>7</v></c><c r="C1"><f>A1*2</f><v>42</v></c>`) {
		t.Fatal(got)
	}
	if got := recalculationPart(t, file, "xl/workbook.xml"); !strings.Contains(got, "fullCalcOnLoad") {
		t.Fatal("the request for a calculation is gone")
	}
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	if rig.calls != 1 {
		t.Fatalf("%d calculations", rig.calls)
	}
}

func TestSheetRecalculationNeverReplacesANewerVersion(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.during = func(context.Context) error {
		rig.during = nil
		rig.save(t, 1, recalculationBook(t, "<v>42</v>", false))
		return nil
	}
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 2, "current", "")
	if actor := rig.head(t).Manifest.Actor; actor != "user:"+rig.userID {
		t.Fatalf("the person's version was replaced by %s", actor)
	}
}

func TestSheetRecalculationWaitsForAnEditor(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	boot, now, err := rig.d.human.clock.Now()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, rig.db, `DELETE FROM mooring_edit_leases WHERE page_id='native-page'`)
	mustExec(t, rig.db, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES('native-page',?,?,'editor',1000,?,?)`,
		rig.wsID, "user:"+rig.userID, boot, int64(now+time.Hour))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 1, "pending", "")
	if _, _, _, attempts := rig.row(t); attempts != 0 || rig.calls != 0 {
		t.Fatalf("%d attempts, %d calculations", attempts, rig.calls)
	}
	mustExec(t, rig.db, `UPDATE mooring_edit_leases SET expires_ns=0 WHERE page_id='native-page'`)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	rig.work(t)
	rig.expect(t, 2, "current", "")
}

func TestSheetRecalculationRestartAndFailure(t *testing.T) {
	rig := newRecalculationRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.p.request(rig.scope)
	if err := rig.p.admit(t.Context(), <-rig.p.queue); err != nil {
		t.Fatal(err)
	}

	// The server stops during the calculation: that is no attempt.
	stopped, stop := context.WithCancel(t.Context())
	rig.during = func(ctx context.Context) error { stop(); <-ctx.Done(); return ctx.Err() }
	if err := rig.p.drain(stopped); err == nil {
		t.Fatal("drain went on after the stop")
	}
	if state, _, _, attempts := rig.row(t); state != "pending" || attempts != 0 {
		t.Fatalf("after a stop: %s, %d attempts", state, attempts)
	}

	// It takes too long: the Sheet stays as it is, with the reason.
	rig.p.timeout = 20 * time.Millisecond
	rig.during = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	rig.work(t)
	rig.expect(t, 1, "failed", "timeout")

	// The process ended during each attempt.
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='pending',reason='',attempts=3,updated_at='2026-01-01T00:00:00Z'`)
	calls := rig.calls
	rig.work(t)
	rig.expect(t, 1, "failed", "attempts")
	if rig.calls != calls {
		t.Fatal("tried again")
	}

	// A new worker on the same database continues with what was pending.
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='pending',reason='',attempts=1,updated_at='2026-01-01T00:00:00Z'`)
	rig.during = nil
	rig.p = newSheetRecalculations(rig.d, rig.db, newTestLogger(), rig.p.calculate)
	rig.work(t)
	rig.expect(t, 2, "current", "")
}
