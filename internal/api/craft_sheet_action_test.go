package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"math/rand"
	"net/http/httptest"
	"strconv"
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
	if gen != "" {
		r.Header.Set("X-Craft-Generation", gen)
	}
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
			a.Action, a.Range, a.Sheet, a.UndoOf, a.Base = "undo", "", "", got.Operation, "3"
			if tc.name == "insert_columns" {
				s.savedBy("agent:later", 3)
				a.Base = "4"
				if w := s.lineAction(token, gen, "", &a); w.Code != 409 || s.head() != 4 {
					t.Fatalf("undo over agent %d %s", w.Code, w.Body)
				}
				return
			}
			undo := s.lineAction(token, gen, "", &a)
			if undo.Code != 201 || s.head() != 4 || !bytes.Contains(undo.Body.Bytes(), []byte(craftContentHash(personLineBook(t, "2", "B")))) {
				t.Fatalf("undo %d %s", undo.Code, undo.Body)
			}
			var audits int
			if err := s.f.rig.db.QueryRow("SELECT count(*) FROM audit_logs WHERE entity_id='sheet-own' AND action=? AND json_extract(metadata,'$.version') IN ('3','4')", auditActionCraftSheetSaved).Scan(&audits); err != nil || audits != 2 {
				t.Fatalf("audits %d %v", audits, err)
			}

		})
	}
}

func TestSheetPersonRefusesUnsafeChanges(t *testing.T) {
	for _, name := range []string{"oversize", "import", "protected", "agent", "wrong output", "wrong session", "revoked"} {
		t.Run(name, func(t *testing.T) {
			before := personLineBook(t, "2", "B")
			if name == "oversize" {
				padding := make([]byte, sheetedit.MaxFileBytes)
				rand.New(rand.NewSource(42)).Read(padding)
				before = craftRezip(t, before, func(_ string, b []byte) []byte { return b }, map[string]string{"xl/media/padding.png": string(padding)})
			}
			if name == "protected" {
				before = craftRezip(t, before, craftReplaceIn("xl/worksheets/sheet1.xml", "</sheetData>", `</sheetData><sheetProtection sheet="1"/>`), nil)
			}
			engine := &lineTestEngine{next: personLineBook(t, "3", "B")}
			fixture := editScenarioMadeHere
			if name == "import" {
				fixture = editScenario
			}
			s, _, b, _ := fixture(t, before, engine)
			s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
			adm := s.realtimeAdmission()
			token := adm.SessionToken
			entry := s.m.human.sessionsByHash[sha256.Sum256([]byte(token))]
			a := sheetActionRequest{Session: entry.id, Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: strconv.FormatInt(b.Document.Head, 10), Attempt: "attempt-0001", Action: "insert_rows", Sheet: "Sheet1", Range: "1"}
			want, head := 422, b.Document.Head
			switch name {
			case "oversize":
				w := s.lineAction(token, "1", "", nil)
				if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("8 MiB")) || bytes.Contains(w.Body.Bytes(), []byte(`"available":true`)) {
					t.Fatalf("oversize %d %s", w.Code, w.Body)
				}
			case "import", "protected":
				if w := s.lineAction(token, "1", "", nil); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"available":false`)) {
					t.Fatalf("availability %d %s", w.Code, w.Body)
				}
			case "agent":
				engine.during = func() { s.savedBy("agent:other", 2) }
				want, head = 409, 3
			case "wrong output":
				engine.next = personLineBook(t, "4", "B")
			case "wrong session":
				a.Session = "other"
				want = 400
			case "revoked":
				engine.during = func() { s.m.human.mu.Lock(); defer s.m.human.mu.Unlock(); delete(s.m.human.sessionsByID, entry.id) }
				want = 403
			}
			w := s.lineAction(token, "1", "", &a)
			if w.Code != want || s.head() != head {
				t.Fatalf("got %d %s head %d", w.Code, w.Body, s.head())
			}
		})
	}
}

func TestSheetPersonSort(t *testing.T) {
	book := func(a, b string) []byte {
		_, blank, _ := craftapps.Blank(craftapps.Sheet)
		return craftRezip(t, blank, craftReplaceIn("xl/worksheets/sheet1.xml", "<sheetData/>", `<sheetData><row r="1"><c r="A1"><v>`+a+`</v></c></row><row r="2"><c r="A2"><v>`+b+`</v></c></row></sheetData>`), nil)
	}
	engine := &lineTestEngine{next: book("1", "2")}
	s, _, _, _ := editScenarioMadeHere(t, book("2", "1"), engine)
	s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
	token := s.humanSession()
	gen := s.humanLease(token)
	entry := s.m.human.sessionsByHash[sha256.Sum256([]byte(token))]
	header := false
	a := sheetActionRequest{Session: entry.id, Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: "2", Attempt: "sort-0001", Action: "sort", Sheet: "Sheet1", Range: "A1:A2", Header: &header, Language: "cs", By: []sheetSortKey{{"A", "asc"}}}
	for _, change := range []func(*sheetActionRequest){
		func(r *sheetActionRequest) { r.Header = nil },
		func(r *sheetActionRequest) { r.Language = "xx" },
		func(r *sheetActionRequest) { r.By = []sheetSortKey{{"B", "asc"}} },
		func(r *sheetActionRequest) { r.By = append(r.By, sheetSortKey{"A", "desc"}) },
		func(r *sheetActionRequest) { r.Action = "delete_rows"; r.Range = "1" },
	} {
		bad := a
		change(&bad)
		if _, err := bad.plan(); err == nil {
			t.Fatalf("invalid sort accepted: %+v", bad)
		}
	}
	if w := s.lineAction(token, gen, "", nil); !bytes.Contains(w.Body.Bytes(), []byte(`"sort":{"available":true`)) || bytes.Contains(w.Body.Bytes(), []byte(`"sortHints"`)) {
		t.Fatal(w.Body.String())
	}
	if w := s.lineAction(token, gen, "", &a); w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	a.Language = "sk"
	if w := s.lineAction(token, gen, "", &a); w.Code != 409 {
		t.Fatalf("changed sort replay %d %s", w.Code, w.Body)
	}
}
func TestSheetPersonConcurrentRetry(t *testing.T) {
	for _, mode := range []string{"lease", "chat"} {
		for _, different := range []bool{false, true} {
			t.Run(mode+"/different="+strconv.FormatBool(different), func(t *testing.T) {
				engine := &lineTestEngine{next: personLineBook(t, "3", "B")}
				s, _, _, _ := editScenarioMadeHere(t, personLineBook(t, "2", "B"), engine)
				s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
				var token, gen string
				if mode == "chat" {
					adm := s.realtimeAdmission()
					token, gen = adm.SessionToken, adm.Generation
				} else {
					token = s.humanSession()
					gen = s.humanLease(token)
				}
				entry := s.m.human.sessionsByHash[sha256.Sum256([]byte(token))]
				a := sheetActionRequest{Session: entry.id, Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: "2", Attempt: "concurrent-1234", Sheet: "Sheet1", Action: "insert_rows", Range: "1"}
				// Pause the first handler after its head read. Let the retry publish
				// before resuming the first handler with the same candidate bytes.
				entered, resume := make(chan struct{}), make(chan struct{})
				engine.during = func() { engine.during = nil; close(entered); <-resume }
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- s.lineAction(token, gen, "", &a) }()
				select {
				case <-entered:
				case early := <-done:
					t.Fatalf("first request returned %d %s", early.Code, early.Body)
				}
				retry := a
				if different {
					retry.Range = "2"
				}
				winner := s.lineAction(token, gen, "", &retry)
				close(resume)
				other := <-done
				if winner.Code != 201 || (!different && (other.Code != 200 || other.Body.String() != winner.Body.String())) || (different && other.Code != 409) {
					t.Fatalf("winner %d %s, other %d %s", winner.Code, winner.Body, other.Code, other.Body)
				}
				var audits int
				if err := s.f.rig.db.QueryRow("SELECT count(*) FROM audit_logs WHERE entity_id='sheet-own' AND action=? AND json_extract(metadata,'$.version')='3'", auditActionCraftSheetSaved).Scan(&audits); err != nil || audits != 1 || s.head() != 3 {
					t.Fatalf("audits %d head %d err %v", audits, s.head(), err)
				}
			})
		}
	}
}

func TestSheetActionRefusesStaleOrMissingGeneration(t *testing.T) {
	testSheetActionLeaseFence(t)
}

// Use a workbook and the actual generation header, unlike the Word save route.
func testSheetActionLeaseFence(t *testing.T) {
	engine := &lineTestEngine{next: personLineBook(t, "3", "B")}
	s, _, _, _ := editScenarioMadeHere(t, personLineBook(t, "2", "B"), engine)
	s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
	token := s.humanSession()
	old := s.humanLease(token)
	entry := s.m.human.sessionsByHash[sha256.Sum256([]byte(token))]
	a := sheetActionRequest{Session: entry.id, Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: "2", Attempt: "unique-1234", Sheet: "Sheet1", Action: "insert_rows", Range: "1"}
	if w := craftNativeLeaseCall(s.m.human, s.human, token, "sheet-own", "release", `{"generation":"`+old+`"}`); w.Code != 200 {
		t.Fatalf("release: %d %s", w.Code, w.Body)
	}
	refuse := func(name, gen string, want int) {
		t.Helper()
		w := s.lineAction(token, gen, "", &a)
		if head := s.head(); w.Code != want || engine.runs != 0 || head != 2 {
			t.Fatalf("%s: %d %s, runs %d, head %d", name, w.Code, w.Body, engine.runs, head)
		}
	}
	refuse("released lease", old, 409)
	current := s.humanLease(token)
	if current == old {
		t.Fatal("reacquisition reused the released generation")
	}
	refuse("stale generation", old, 409)
	refuse("missing generation", "", 400)
	if w := s.lineAction(token, current, "", &a); w.Code != 201 || engine.runs != 1 || s.head() != 3 {
		t.Fatalf("current generation: %d %s, runs %d, head %d", w.Code, w.Body, engine.runs, s.head())
	}
}
