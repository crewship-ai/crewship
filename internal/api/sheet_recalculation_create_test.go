package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// withRecalculations wires the calculation as the server does. The first
// version of a document is written with it on; the other initialize tests leave
// it out.
func withRecalculations(t *testing.T, d *craftNativeDocumentsHTTP) *sheetRecalculations {
	t.Helper()
	d.profiles["gridcraft"] = CraftNativeDocumentProfile{Application: "gridcraft", Workbook: true}
	p := newSheetRecalculations(d, d.human.pages.db, newTestLogger(), func(_ context.Context, _ CraftNativeDocumentProfile, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
		return sheetresults.Write(file, func(_, _ string) (sheetresults.Value, bool) {
			return sheetresults.Value{Kind: sheetresults.Number, Number: 42}, true
		})
	})
	d.recalculations, d.human.recalculations = p, p
	return p
}

func initializeDocument(d *craftNativeDocumentsHTTP, ctx context.Context, page, application string, data []byte) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"application_id": application, "bytes": data})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/@"+page+"/craft/initialize", bytes.NewReader(body)).WithContext(ctx)
	r.SetPathValue("slug", "@"+page)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.initialize(w, r)
	return w
}

func createdDocument(t *testing.T, w *httptest.ResponseRecorder) (made craftNativeInitializeResponse) {
	t.Helper()
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &made) != nil || made.Version != "1" || made.Token == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	return made
}

// saveCreated is the creator's first save, with the session and the lease the
// creation returned.
func saveCreated(d *craftNativeDocumentsHTTP, ctx context.Context, slug string, made craftNativeInitializeResponse, file []byte) *httptest.ResponseRecorder {
	application, _ := d.application("gridcraft")
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/"+slug+"/craft/document/save", workbookSnapshotReader(craftNativeSnapshotBody{
		WorkspaceID: WorkspaceIDFromContext(ctx), PageID: made.PageID, ApplicationID: "gridcraft",
		EnginePin: mooring.NewNativeStore(nil, application.Store).EnginePin(), SessionID: made.SessionID, Generation: made.Generation,
		BaseVersion: "1", EditorRevision: "doc-1:1", ContentHash: workbookHash(file), Bytes: file,
	})).WithContext(ctx)
	r.SetPathValue("slug", slug)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Craft-Session", made.Token)
	w := httptest.NewRecorder()
	d.saveSnapshot(w, r)
	return w
}

func TestSheetGateNewDocument(t *testing.T) {
	setup := func(t *testing.T) (*pagesTransferRig, *craftNativeDocumentsHTTP, context.Context, *sheetRecalculations) {
		t.Helper()
		f, h, ctx := craftNativeHTTPFixture(t)
		sheet := mooring.NativeStoreConfig{Application: "gridcraft", Format: mooring.NativeFormatWorkbook, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Validate: craftWorkbookValidate}
		word := sheet
		word.Application, word.Format, word.Validate = "wordcraft", "", func(context.Context, []byte) error { return nil }
		d := newCraftNativeDocumentsHTTP(h, map[string]craftNativeApplication{"gridcraft": {Store: sheet}, "wordcraft": {Store: word}})
		f.seedPage(t, "new-page", "new-page", "New", f.userID, "")
		return f, d, ctx, withRecalculations(t, d)
	}
	healthy, edited := recalculationBook(t, "<v>42</v>", false), recalculationBook(t, "<v>43</v>", false)
	version := func(t *testing.T, f *pagesTransferRig, page string) (n int64) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, page).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	calculating := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"calculating"`) {
			t.Fatalf("%d %s, want calculating", w.Code, w.Body)
		}
	}

	t.Run("a healthy Sheet is saved right away", func(t *testing.T) {
		f, d, ctx, _ := setup(t)
		made := createdDocument(t, initializeDocument(d, ctx, "new-page", "gridcraft", healthy))
		if w := saveCreated(d, ctx, "new-page", made, edited); w.Code != 200 || version(t, f, "new-page") != 2 {
			t.Fatalf("first save: %d %s", w.Code, w.Body)
		}
	})
	t.Run("one without results stays closed until calculated", func(t *testing.T) {
		f, d, ctx, p := setup(t)
		made := createdDocument(t, initializeDocument(d, ctx, "new-page", "gridcraft", recalculationBook(t, "<v>0</v>", true)))
		calculating(t, craftNativeLeaseCall(d.human, ctx, made.Token, "new-page", "acquire", `{}`))
		if w := saveCreated(d, ctx, "new-page", made, edited); w.Code == 200 || version(t, f, "new-page") != 1 {
			t.Fatalf("saved over it: %d %s", w.Code, w.Body)
		}
		if err := p.drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if w := craftNativeLeaseCall(d.human, ctx, made.Token, "new-page", "acquire", `{}`); w.Code != 200 || version(t, f, "new-page") != 2 {
			t.Fatalf("after the calculation: %d %s, version %d", w.Code, w.Body, version(t, f, "new-page"))
		}
	})
	t.Run("the server stopped before it checked the file", func(t *testing.T) {
		f, d, ctx, _ := setup(t)
		made := createdDocument(t, initializeDocument(d, ctx, "new-page", "gridcraft", healthy))
		mustExec(t, f.db, `DELETE FROM sheet_recalculations`)
		calculating(t, saveCreated(d, ctx, "new-page", made, edited))
		if version(t, f, "new-page") != 1 {
			t.Fatal("saved over a file nobody checked")
		}
	})
	t.Run("only the first version is exempt", func(t *testing.T) {
		f, d, ctx, _ := setup(t)
		made := createdDocument(t, initializeDocument(d, ctx, "new-page", "gridcraft", healthy))
		mustExec(t, f.db, `DELETE FROM sheet_recalculations`)
		if w := initializeDocument(d, ctx, "new-page", "gridcraft", edited); w.Code != http.StatusConflict {
			t.Fatalf("created again: %d %s", w.Code, w.Body)
		}
		// Neither the creator's session nor the refused attempt opens a way around the check.
		calculating(t, saveCreated(d, ctx, "new-page", made, edited))
		var hash string
		if err := f.db.QueryRow(`SELECT b.hash` + sheetHeadFile + ` AND h.page_id='new-page'`).Scan(&hash); err != nil || "sha256:"+strings.TrimPrefix(hash, "sha256:") != workbookHash(healthy) || version(t, f, "new-page") != 1 {
			t.Fatal("the existing document changed", hash, err)
		}
	})
	t.Run("the check itself failed", func(t *testing.T) {
		f, d, ctx, p := setup(t)
		working, broken := p.db, testutil.MigratedDB(t).DB
		_ = broken.Close()
		p.db = broken
		made := createdDocument(t, initializeDocument(d, ctx, "new-page", "gridcraft", healthy))
		p.db = working
		if w := saveCreated(d, ctx, "new-page", made, edited); w.Code == 200 || version(t, f, "new-page") != 1 {
			t.Fatalf("saved over a file nobody checked: %d %s", w.Code, w.Body)
		}
		if w := craftNativeLeaseCall(d.human, ctx, made.Token, "new-page", "acquire", `{}`); w.Code != 200 {
			t.Fatalf("the next look checks it: %d %s", w.Code, w.Body)
		}
	})
	t.Run("a Word document", func(t *testing.T) {
		f, d, ctx, _ := setup(t)
		createdDocument(t, initializeDocument(d, ctx, "new-page", "wordcraft", []byte(`{"v":1}`)))
		var n int
		if err := f.db.QueryRow(`SELECT count(*) FROM sheet_recalculations`).Scan(&n); err != nil || n != 0 {
			t.Fatal("a Word document got a calculation record", n, err)
		}
	})
	t.Run("a stranger still cannot create one", func(t *testing.T) {
		f, d, ctx, _ := setup(t)
		mustExec(t, f.db, `UPDATE pages SET owner_user_id=? WHERE id='new-page'`, f.adminID)
		mustExec(t, f.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('new-page','user',?,'write',?)`, f.userID, f.adminID)
		if w := initializeDocument(d, ctx, "new-page", "gridcraft", healthy); w.Code != 403 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	// A crew's shared file and a chat file are published by the server itself.
	for name, open := range map[string]func(*crewDocRig) *httptest.ResponseRecorder{
		"a crew's shared file": func(g *crewDocRig) *httptest.ResponseRecorder { return g.open(g.upload) },
		"a chat file":          func(g *crewDocRig) *httptest.ResponseRecorder { return g.openInChat(g.upload, "att-doc") },
	} {
		t.Run(name, func(t *testing.T) {
			g := newCrewDocRig(t)
			withRecalculations(t, g.d)
			made := createdDocument(t, open(g))
			var slug string
			if err := g.f.db.QueryRow(`SELECT slug FROM pages WHERE id=?`, made.PageID).Scan(&slug); err != nil {
				t.Fatal(err)
			}
			file := craftTestWorkbook(t, "xlsx", "changed plan")
			if w := saveCreated(g.d, g.upload, slug, made, file); w.Code != 200 {
				t.Fatalf("first save: %d %s", w.Code, w.Body)
			}
		})
	}
}

// Everybody in the workspace reads the journal, so only a Sheet they may know
// about is named there. The audit log keeps both.
func TestSheetGateEditAnywayIsAudited(t *testing.T) {
	for name, private := range map[string]int{"private": 1, "for the workspace": 0} {
		t.Run(name, func(t *testing.T) {
			rig := newGateRig(t)
			rig.unknown = "B1"
			rig.save(t, 0, recalculationBook(t, "", true))
			rig.refused(t, "calculating")
			rig.work(t)
			mustExec(t, rig.db, `UPDATE pages SET private_audience=? WHERE id='native-page'`, private)
			// The change of audience ends the open session.
			rig.token, rig.session = craftNativeIssued(t, rig.d.human, rig.ctx)
			if code := rig.decide(t, "edit_anyway", rig.state(t).Version); code != 200 {
				t.Fatal(code)
			}
			var audited, chained int
			if err := rig.db.QueryRow(`SELECT count(*), count(j.id) FROM audit_logs a LEFT JOIN journal_entries j ON j.id=a.id AND j.actor_id=a.user_id AND j.entry_hash<>'' WHERE a.action=?`, auditActionSheetEditAnyway).Scan(&audited, &chained); err != nil || audited != 1 || chained != 1-private {
				t.Fatal(audited, chained, err)
			}
		})
	}
}
