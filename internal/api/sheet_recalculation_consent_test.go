package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// newRecalculatedScenario is a Sheet whose file asks to be calculated.
func newRecalculatedScenario(t *testing.T) *sitScenario {
	t.Helper()
	return newSheetITScenario(t, craftRezip(t, sitDefaultWorkbook(), func(name string, b []byte) []byte {
		if name != "xl/workbook.xml" {
			return b
		}
		return []byte(strings.Replace(string(b), "</sheets>", `</sheets><calcPr fullCalcOnLoad="1"/>`, 1))
	}, nil))
}

// recalculated is the server's own version over base, as its worker saves it.
func (s *sitScenario) recalculated(base int64) {
	s.t.Helper()
	application, _ := s.m.documents.application("gridcraft")
	store := (&sheetRecalculations{d: s.m.documents, db: s.f.rig.db}).store(application)
	file := craftRezip(s.t, s.stored(base), func(name string, b []byte) []byte {
		return []byte(strings.Replace(string(b), `<calcPr fullCalcOnLoad="1"/>`, "", 1))
	}, nil)
	receipt, err := store.SaveRecalculated(s.t.Context(), mooring.EditLeaseScope{WorkspaceID: s.f.a.WorkspaceID, ArtifactID: "sheet-own"}, base, file, "Recalculated automatically (0 results changed)",
		func(context.Context, *sql.Tx, artifacts.VersionReceipt, []byte) error { return nil })
	if err != nil || receipt.Version != base+1 {
		s.t.Fatalf("recalculation: %+v %v", receipt, err)
	}
}

// savedBy is a version saved outside the chat, with the words of a recalculation.
func (s *sitScenario) savedBy(actor string, base int64) {
	s.t.Helper()
	mustExec(s.t, s.f.rig.db, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,message,actor,created_at)
		SELECT workspace_id,page_id,?,manifest_json,'Recalculated automatically (0 results changed)',?,'2026-12-22T08:00:00Z' FROM artifact_versions WHERE page_id='sheet-own' AND version=?`, base+1, actor, base)
	mustExec(s.t, s.f.rig.db, `UPDATE artifact_version_heads SET latest_version=? WHERE page_id='sheet-own'`, base+1)
}

func TestSheetConsentSurvivesARecalculationOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		moves  func(*sitScenario) // from version 1
		stands bool
	}{
		"recalculated":                       {func(s *sitScenario) { s.recalculated(1) }, true},
		"saved by somebody else":             {func(s *sitScenario) { s.savedBy("user:another", 1) }, false},
		"saved by the same person":           {func(s *sitScenario) { s.savedBy("user:"+s.f.a.HumanUserID, 1) }, false},
		"saved by an agent":                  {func(s *sitScenario) { s.savedBy("agent:another", 1) }, false},
		"somebody else's, then recalculated": {func(s *sitScenario) { s.savedBy("user:another", 1); s.recalculated(2) }, false},
		"recalculated, then somebody else's": {func(s *sitScenario) { s.recalculated(1); s.savedBy("user:another", 2) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("before the first write", func(t *testing.T) {
				s := newRecalculatedScenario(t)
				if err, _ := s.sendSeen("1"); !errors.Is(err, errScenarioModel) {
					t.Fatal(err)
				}
				tc.moves(s)
				head := s.head()
				call := s.agent()
				text, refused := s.toolCall(call, "craft_sheet_apply", map[string]any{"generation": s.acquire(call), "base_version": "1", "request_id": "after-calculation",
					"commands": sitCommands(sitCmd("cell.set", map[string]any{"sheet": "L", "cell": "B7", "input": "done"}))})
				if tc.stands && (refused || s.head() != head+1) {
					t.Fatalf("asked again: %s", text)
				}
				if !tc.stands && (!refused || !strings.Contains(text, CraftSheetReasonConsentStale) || s.head() != head) {
					t.Fatalf("written without consent: %s", text)
				}
			})
			t.Run("before sending", func(t *testing.T) {
				s := newRecalculatedScenario(t)
				tc.moves(s)
				want := chatbridge.ErrArtifactConsentStale
				if tc.stands {
					want = errScenarioModel
				}
				if err, _ := s.sendSeen("1"); !errors.Is(err, want) {
					t.Fatalf("%v, want %v", err, want)
				}
				if v, ok := consentOf(t, s.chatRunScenario); ok != tc.stands || ok && v != s.head() {
					t.Fatalf("consent for %d (recorded: %v)", v, ok)
				}
			})
		})
	}
}

// A person's save on the version before a recalculation is merged into it.
func TestSheetRealtimeSaveMergesARecalculation(t *testing.T) {
	s := newRecalculatedScenario(t)
	s.send("Read the status cells", true)
	editor := s.realtimeAdmission()
	s.recalculated(1)
	cells := sitInitialL()
	cells["B2"] = "typed meanwhile"
	submitted := craftRezip(t, sitWorkbook(cells, sitInitialOther()), func(name string, b []byte) []byte {
		if name == "xl/workbook.xml" {
			return []byte(strings.Replace(string(b), "</sheets>", `</sheets><calcPr fullCalcOnLoad="1"/>`, 1))
		}
		return b
	}, nil)
	w := s.humanSaveWith(editor.SessionToken, editor.Generation, "1", submitted, "after-calculation", "", map[string]string{"X-Craft-Touched": `["'L'!B2"]`})
	if w.Code != http.StatusOK || s.head() != 3 || s.headSheets(editor.SessionToken)["L"]["B2"] != "typed meanwhile" {
		t.Fatalf("save: %d %s, version %d", w.Code, w.Body, s.head())
	}
}
