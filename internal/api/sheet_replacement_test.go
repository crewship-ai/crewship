package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// put sends a restore of target or an import of file through its route.
func (rig *gateRig) put(t *testing.T, generation string, target int64, file []byte) *httptest.ResponseRecorder {
	t.Helper()
	application, _ := rig.d.application("gridcraft")
	body := craftNativeSnapshotBody{WorkspaceID: rig.wsID, PageID: "native-page", ApplicationID: "gridcraft", EnginePin: mooring.NewNativeStore(nil, application.Store).EnginePin(),
		SessionID: rig.session, Generation: generation, BaseVersion: strconv.FormatInt(rig.head(t).LatestVersion, 10), EditorRevision: "doc-1:7"}
	operation, handler := "restore", rig.d.restoreSnapshot
	if file != nil {
		body.Bytes, body.ContentHash = file, workbookHash(file)
		operation, handler = "import", rig.d.importSnapshot
	} else {
		body.TargetVersion = strconv.FormatInt(target, 10)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/document/"+operation, workbookSnapshotReader(body)).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

// acceptProposal accepts an agent's proposal over version base.
func (rig *gateRig) acceptProposal(t *testing.T, generation string, base int64) *httptest.ResponseRecorder {
	t.Helper()
	application, _ := rig.d.application("gridcraft")
	id, file := "ncp_"+strings.Repeat("a", 24), rig.changed(t, "<v>21</v>", "<v>25</v>")
	mustExec(t, rig.db, `INSERT INTO craft_native_proposals(id,page_id,workspace_id,application_id,engine_pin,author_actor_id,request_id,base_version,summary,content_hash,content) VALUES(?,'native-page',?,'gridcraft',?,'agent:proposal-agent','req-1',?,'',?,?)`,
		id, rig.wsID, mooring.NewNativeStore(nil, application.Store).EnginePin(), base, workbookHash(file), file)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/proposals/"+id+"/accept", strings.NewReader(`{"sessionId":"`+rig.session+`","generation":"`+generation+`"}`)).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.SetPathValue("proposalID", id)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	rig.d.acceptProposal(w, r)
	return w
}

// changed is the current file with another cell value.
func (rig *gateRig) changed(t *testing.T, from, to string) []byte {
	t.Helper()
	return craftRezip(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, func(name string, b []byte) []byte {
		if name == "xl/worksheets/sheet1.xml" {
			return []byte(strings.Replace(string(b), from, to, 1))
		}
		return b
	}, nil)
}

// toRestore acquires the lease of a Sheet that cannot be edited.
func (rig *gateRig) toRestore(t *testing.T) string {
	t.Helper()
	w := rig.lease("acquire", `{"purpose":"restore"}`)
	var view struct {
		Generation string `json:"generation"`
		Mine       bool   `json:"mine"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || !view.Mine {
		t.Fatalf("acquire to restore: %d %s", w.Code, w.Body)
	}
	return view.Generation
}

// restart drops everything the server only had in memory and does what the
// worker does when it starts.
func (rig *gateRig) restart(t *testing.T) {
	t.Helper()
	for len(rig.p.queue) > 0 {
		<-rig.p.queue
	}
	rig.p.queued.Clear()
	if err := rig.p.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := rig.p.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (rig *gateRig) records(t *testing.T) (n int) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT count(*) FROM sheet_recalculations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSheetReplacementRestoresAHealthyVersionAfterTheSweep(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if err := rig.p.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := rig.records(t); n != 1 {
		t.Fatalf("%d records after the sweep, want only the current file's", n)
	}
	if w := rig.put(t, generation, 1, nil); w.Code != 200 {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	rig.expect(t, 3, "current", "")
	// The same editor goes on under the same lease.
	rig.edit(t, generation, "<v>21</v>", "<v>23</v>")
	if rig.calls != 0 {
		t.Fatalf("a healthy file was calculated %d times", rig.calls)
	}
}

func TestSheetReplacementRestoresTheUploadedFile(t *testing.T) {
	for name, forget := range map[string]string{
		"known":                       "",
		"from before the records":     `DELETE FROM sheet_recalculations WHERE state='failed'`,
		"nothing recorded about any":  `DELETE FROM sheet_recalculations`,
		"the calculation had stopped": `UPDATE sheet_recalculations SET reason='attempts',attempts=3 WHERE state='failed'`,
	} {
		t.Run(name, func(t *testing.T) {
			rig := newGateRig(t)
			rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
			rig.refused(t, "calculating")
			rig.work(t)
			rig.expect(t, 2, "current", "")
			generation := rig.acquired(t)
			if forget != "" {
				mustExec(t, rig.db, forget)
			}
			if w := rig.put(t, generation, 1, nil); w.Code != 200 {
				t.Fatalf("restore: %d %s", w.Code, w.Body)
			}
			// Recorded with the version, so nothing depends on this process.
			rig.expect(t, 3, "pending", "")
			if w := rig.tryEdit(t, generation, "<v>21</v>", "<v>22</v>"); w.Code != 409 || !strings.Contains(w.Body.String(), "calculating") {
				t.Fatalf("a save over the restored file: %d %s", w.Code, w.Body)
			}
			if got := rig.state(t); got.State != "pending" || got.CanEdit || got.Version != "3" {
				t.Fatalf("%+v", got)
			}
			rig.restart(t) // also shows that the lease was given back
			rig.expect(t, 4, "current", "")
			if got := rig.state(t); !got.CanEdit {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestSheetReplacementRestoresAVersionWithAnUnknownFunction(t *testing.T) {
	rig := newUnknownRig(t)
	rig.save(t, 2, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if err := rig.p.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := rig.put(t, generation, 2, nil); w.Code != 200 {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	rig.expect(t, 5, "incomplete", "functions")
	if got := rig.state(t); got.CanEdit || !got.CanConfirm || !got.CanRestore {
		t.Fatalf("%+v", got)
	}
	if code := rig.decide(t, "edit_anyway", "5"); code != 200 {
		t.Fatal(code)
	}
	rig.acquired(t)
}

// Restoring is the way out of a Sheet that could not be calculated.
func TestSheetReplacementRestoresOverAFailure(t *testing.T) {
	for _, reason := range []string{"timeout", "engine", "attempts", "storage", "unreadable", "invalid"} {
		t.Run(reason, func(t *testing.T) {
			rig := newGateRig(t)
			rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
			rig.save(t, 1, recalculationBook(t, "<v>0</v>", true))
			rig.refused(t, "calculating")
			mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason=?`, reason)
			rig.refused(t, CraftSheetReasonNotCalculated)
			if got := rig.state(t); got.State != "failed" || !got.CanRestore {
				t.Fatalf("%+v", got)
			}
			generation := rig.toRestore(t)
			// That lease changes nothing for an ordinary save.
			if w := rig.tryEdit(t, generation, "<v>21</v>", "<v>22</v>"); w.Code != 409 || !strings.Contains(w.Body.String(), CraftSheetReasonNotCalculated) {
				t.Fatalf("a save: %d %s", w.Code, w.Body)
			}
			if w := rig.put(t, generation, 1, nil); w.Code != 200 {
				t.Fatalf("restore: %d %s", w.Code, w.Body)
			}
			rig.expect(t, 3, "current", "")
			rig.edit(t, rig.acquired(t), "<v>21</v>", "<v>22</v>")
		})
	}
}

func TestSheetReplacementImportsOverASheet(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	if w := rig.put(t, generation, 0, rig.changed(t, "<v>21</v>", "<v>22</v>")); w.Code != 200 {
		t.Fatalf("a healthy file: %d %s", w.Code, w.Body)
	}
	rig.expect(t, 2, "current", "")
}

func TestSheetReplacementImportsOverAFailure(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='timeout'`)
	if w := rig.put(t, rig.toRestore(t), 0, rig.changed(t, "<v>21</v>", "<v>22</v>")); w.Code != 200 {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	rig.expect(t, 2, "pending", "")
	rig.result = 44
	rig.restart(t)
	rig.expect(t, 3, "current", "")
	if !strings.Contains(recalculationPart(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, "xl/worksheets/sheet1.xml"), "<v>44</v>") {
		t.Fatal("the imported file was not calculated")
	}
}

// An import over a Sheet keeps its workbook, so what cannot be calculated in it stays known.
func TestSheetReplacementImportKeepsTheUnknownFunction(t *testing.T) {
	rig := newUnknownRig(t)
	if w := rig.put(t, rig.toRestore(t), 0, rig.changed(t, "<v>21</v>", "<v>22</v>")); w.Code != 200 {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	rig.expect(t, 3, "pending", "")
	rig.restart(t)
	rig.expect(t, 3, "incomplete", "functions")
	rig.refused(t, CraftSheetReasonNotCalculated)
}

func TestSheetReplacementKeepsTheOtherRules(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	rig.save(t, 1, recalculationBook(t, "<v>0</v>", true))
	t.Run("not while it is being calculated", func(t *testing.T) {
		if w := rig.lease("acquire", `{"purpose":"restore"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "calculating") || !strings.Contains(w.Body.String(), "Try again in a moment") {
			t.Fatal(w.Code, w.Body)
		}
	})
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='timeout'`)
	t.Run("only to restore", func(t *testing.T) {
		for operation, body := range map[string]string{"acquire": `{"purpose":"edit"}`, "release": `{"generation":"1","purpose":"restore"}`} {
			if w := rig.lease(operation, body); w.Code != 400 {
				t.Fatal(operation, w.Code, w.Body)
			}
		}
	})
	t.Run("not without the lease", func(t *testing.T) {
		if w := rig.put(t, "1", 1, nil); w.Code != 409 {
			t.Fatal(w.Code, w.Body)
		}
	})
	generation := rig.toRestore(t)
	t.Run("not under somebody else's lease", func(t *testing.T) {
		other := rig.open(t, "")
		if w := other.lease("acquire", `{"purpose":"restore"}`); w.Code != 409 {
			t.Fatal(w.Code, w.Body)
		}
		if w := other.put(t, generation, 1, nil); w.Code != 409 {
			t.Fatal(w.Code, w.Body)
		}
	})
	t.Run("nothing else under this lease", func(t *testing.T) {
		if w := rig.tryEdit(t, generation, "<v>21</v>", "<v>22</v>"); w.Code != 409 || !strings.Contains(w.Body.String(), CraftSheetReasonNotCalculated) {
			t.Fatal("save:", w.Code, w.Body)
		}
		for _, version := range []int64{1, 2} {
			if status, code := rig.share(t, generation, version); status != 409 {
				t.Fatal("share:", version, status, code)
			}
		}
		if w := rig.acceptProposal(t, generation, 2); w.Code != 409 || !strings.Contains(w.Body.String(), CraftSheetReasonNotCalculated) {
			t.Fatal("proposal:", w.Code, w.Body)
		}
		if got := rig.sharedVersion(t); got != 0 {
			t.Fatal("shared", got)
		}
	})
	if got := rig.head(t).LatestVersion; got != 2 {
		t.Fatalf("a refused change wrote version %d", got)
	}
}

// A current file that counted as an earlier version was never calculated and
// offered no way to ask for it.
func TestSheetGateCalculatesAnEarlierVersionThatIsCurrentAgain(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='earlier_version'`)
	rig.restart(t)
	if got := rig.state(t); got.State != "pending" || got.CanEdit {
		t.Fatalf("%+v", got)
	}
	rig.refused(t, "calculating")
	rig.work(t)
	rig.expect(t, 2, "current", "")
	rig.acquired(t)
}

// A Sheet opened from a chat has no edit lease.
func TestSheetReplacementRestoresInAChatSession(t *testing.T) {
	s := newSheetITScenario(t, sitWorkbook(sitCells{"A1": "one"}, sitCells{"A1": "other"}))
	s.send("Look at the Sheet", true)
	admission := s.realtimeAdmission()
	saved := s.humanSaveWith(admission.SessionToken, admission.Generation, "1", sitWorkbook(sitCells{"A1": "two"}, sitCells{"A1": "other"}), "chat-restore", "", map[string]string{"X-Craft-Touched": `["'L'!A1"]`})
	if saved.Code != 200 || s.head() != 2 {
		t.Fatalf("save: %d %s", saved.Code, saved.Body)
	}
	restore := func(generation string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(craftNativeSnapshotBody{WorkspaceID: s.f.a.WorkspaceID, PageID: "sheet-own", ApplicationID: "gridcraft", EnginePin: mooring.NewNativeStore(nil, s.store).EnginePin(),
			SessionID: admission.SessionID, Generation: generation, BaseVersion: "2", TargetVersion: "1"})
		return s.humanRequest(http.MethodPost, string(body), admission.SessionToken, nil, s.m.documents.restoreSnapshot)
	}
	if w := restore("2"); w.Code != 403 || s.head() != 2 {
		t.Fatalf("another generation: %d %s", w.Code, w.Body)
	}
	if w := restore("1"); w.Code != 200 || s.head() != 3 {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	if got := s.headSheets(admission.SessionToken)["L"]["A1"]; got != "one" {
		t.Fatalf("restored %q", got)
	}
	if w := restore("1"); w.Code != 409 || s.head() != 3 {
		t.Fatalf("over a newer version: %d %s", w.Code, w.Body)
	}
}

// The lease of a Sheet that waits for its results is shown to the people who may
// take it to replace the file. Whoever only reads it learns no more than of any
// other artifact.
func TestLeaseOfASheetWithoutResultsIsShownToItsEditorsOnly(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	rig.save(t, 1, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='engine'`)
	generation := rig.toRestore(t)
	people := map[string]string{"another-editor": "write", "reader": "read", "removed-editor": "write", "guest": "write"}
	tokens, contexts := map[string]string{}, map[string]context.Context{}
	for person, level := range people {
		contexts[person] = craftNativeVersionsUser(t, rig.pagesTransferRig, person, person, true, level)
		tokens[person], _ = craftNativeIssued(t, rig.d.human, contexts[person])
	}
	mustExec(t, rig.db, `UPDATE page_grants SET level='read' WHERE page_id='native-page' AND subject_id='removed-editor'`)
	mustExec(t, rig.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='guest'`)
	for person := range people {
		w := craftNativeLeaseCall(rig.d.human, contexts[person], tokens[person], "native-page", "read", "")
		var view craftNativeLeaseResponse
		_ = json.Unmarshal(w.Body.Bytes(), &view)
		if person == "another-editor" {
			if w.Code != 200 || view.Holder == nil || view.Generation == nil || *view.Generation != generation || view.CanEdit || view.CanWrite || view.CanStopAgent || view.Mine {
				t.Errorf("%s: %d %s", person, w.Code, w.Body)
			}
			continue
		}
		if view.Holder != nil || view.Generation != nil || view.ExpiresAt != nil || view.CanEdit || (person == "reader" && w.Code != 200) || (person == "removed-editor" && w.Code != 403) {
			t.Errorf("%s learns of the lease: %d %s", person, w.Code, w.Body)
		}
	}
}
