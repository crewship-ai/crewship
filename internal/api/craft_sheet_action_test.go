package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

type lineTestEngine struct {
	oneCellEngine
	next   []byte
	during func()
}

func (e *lineTestEngine) Run(_ context.Context, _ []byte, commands []sheetedit.Command) ([]byte, error) {
	e.runs++
	if e.during != nil {
		e.during()
	}
	return e.next, nil
}
func personLineBook(t *testing.T, row, col string) []byte {
	t.Helper()
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	return craftRezip(t, blank, craftReplaceIn("xl/worksheets/sheet1.xml", "<sheetData/>", `<sheetData><row r="`+row+`"><c r="`+col+row+`"><v>5</v></c></row></sheetData>`), nil)
}
func (s *sitScenario) lineAction(token, gen, attempt string, a *sheetActionRequest) *httptest.ResponseRecorder {
	method := "GET"
	var raw []byte
	if a != nil {
		method = "POST"
		raw, _ = json.Marshal(a)
	}
	r := httptest.NewRequest(method, "/?attemptId="+attempt, bytes.NewReader(raw)).WithContext(s.human)
	r.SetPathValue("slug", "sheet-own")
	r.Header.Set("X-Craft-Session", token)
	r.Header.Set("X-Craft-Generation", gen)
	w := httptest.NewRecorder()
	s.m.documents.sheetAction(w, r)
	return w
}
func TestSheetPersonLines(t *testing.T) {
	for _, tc := range []struct {
		name, at, row, col string
		chat               bool
	}{
		{"insert_rows", "1", "3", "B", false}, {"delete_rows", "1", "1", "B", true},
		{"insert_columns", "A", "2", "C", true}, {"delete_columns", "A", "2", "A", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &lineTestEngine{next: personLineBook(t, tc.row, tc.col)}
			s, _, _, _ := editScenarioMadeHere(t, personLineBook(t, "2", "B"), engine)
			s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
			var token, gen string
			if tc.chat {
				adm := s.realtimeAdmission()
				token, gen = adm.SessionToken, adm.Generation
			} else {
				token = s.humanSession()
				gen = s.humanLease(token)
			}
			entry := s.m.human.sessionsByHash[sha256.Sum256([]byte(token))]
			a := sheetActionRequest{Session: entry.id, Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: "2", Attempt: "unique-1234", Sheet: "Sheet1", Action: tc.name, Range: tc.at}
			if w := s.lineAction(token, gen, "", nil); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"available":true`)) {
				t.Fatalf("availability %d %s", w.Code, w.Body)
			}
			if w := s.lineAction(token, "99", "", &a); w.Code < 400 {
				t.Fatalf("stale lease %d", w.Code)
			}
			w := s.lineAction(token, gen, "", &a)
			var got sheetActionReceipt
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Version != "3" || got.Hash != craftContentHash(engine.next) {
				t.Fatalf("save %d %s", w.Code, w.Body)
			}
			for _, retry := range []*httptest.ResponseRecorder{s.lineAction(token, gen, a.Attempt, nil), s.lineAction(token, gen, "", &a)} {
				if retry.Code != 200 || retry.Body.String() != w.Body.String() {
					t.Fatalf("retry %d %s", retry.Code, retry.Body)
				}
			}
			a.Range = "2"
			if tc.at == "A" {
				a.Range = "B"
			}
			if w := s.lineAction(token, gen, "", &a); w.Code != 409 {
				t.Fatalf("reused attempt %d %s", w.Code, w.Body)
			}
			a.Attempt = "unique-2345"
			if w := s.lineAction(token, gen, "", &a); w.Code != 409 || engine.runs != 1 || s.head() != 3 {
				t.Fatalf("stale request %d runs %d", w.Code, engine.runs)
			}
		})
	}
}
