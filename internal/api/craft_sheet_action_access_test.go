package api

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

func TestSheetPersonActionAuthority(t *testing.T) {
	for _, name := range []string{"guest", "read only", "removed", "released lease", "removed in chat"} {
		t.Run(name, func(t *testing.T) {
			engine := &lineTestEngine{next: personLineBook(t, "3", "B")}
			s, _, _, _ := editScenarioMadeHere(t, personLineBook(t, "2", "B"), engine)
			s.m.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return engine }
			var token, gen string
			if name == "removed in chat" {
				adm := s.realtimeAdmission()
				token, gen = adm.SessionToken, adm.Generation
			} else {
				token = s.humanSession()
				gen = s.humanLease(token)
			}
			session := func() string { return s.m.human.sessionsByHash[sha256.Sum256([]byte(token))].id }
			a := sheetActionRequest{Session: session(), Pin: mooring.NewNativeStore(nil, s.store).EnginePin(), Base: "2", Attempt: "access-0001", Action: "insert_rows", Sheet: "Sheet1", Range: "1"}
			saved := s.lineAction(token, gen, "", &a)
			if saved.Code != http.StatusCreated {
				t.Fatalf("save: %d %s", saved.Code, saved.Body)
			}
			if w := s.lineAction(token, gen, a.Attempt, nil); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), saved.Body.Bytes()) {
				t.Fatalf("receipt before loss: %d %s", w.Code, w.Body)
			}

			db, user, ws := s.f.rig.db, s.f.a.HumanUserID, s.f.a.WorkspaceID
			switch name {
			case "guest":
				mustExec(t, db, `UPDATE workspace_members SET access_mode='restricted' WHERE workspace_id=? AND user_id=?`, ws, user)
			case "removed", "removed in chat":
				mustExec(t, db, `DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?`, ws, user)
			case "read only":
				mustExec(t, db, `UPDATE pages SET owner_user_id=?, private_audience=0 WHERE id='sheet-own'`, s.f.rig.adminID)
				mustExec(t, db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('sheet-own','user',?,'read',?)`, user, s.f.rig.adminID)
			case "released lease":
				if w := craftNativeLeaseCall(s.m.human, s.human, token, "sheet-own", "release", `{"generation":"`+gen+`"}`); w.Code != 200 {
					t.Fatalf("release: %d %s", w.Code, w.Body)
				}
			}
			denied := func(what string, w *httptest.ResponseRecorder) {
				t.Helper()
				if w.Code != http.StatusForbidden && !(name == "released lease" && w.Code == http.StatusConflict) || bytes.Contains(w.Body.Bytes(), []byte("operationId")) || bytes.Contains(w.Body.Bytes(), []byte("contentHash")) {
					t.Fatalf("%s: %d %s", what, w.Code, w.Body)
				}
			}
			denied("available actions", s.lineAction(token, gen, "", nil))
			denied("receipt", s.lineAction(token, gen, a.Attempt, nil))
			denied("replay", s.lineAction(token, gen, "", &a))
			a.Base, a.Attempt = "3", "access-0002"
			denied("write", s.lineAction(token, gen, "", &a))
			if name == "read only" {
				// A fresh admission rules out denial solely because the original session expired.
				token = s.humanSession()
				a.Session = session()
				denied("read-only acquire", craftNativeLeaseCall(s.m.human, s.human, token, "sheet-own", "acquire", `{}`))
				denied("read-only member", s.lineAction(token, gen, "", &a))
			}
			if s.head() != 3 || engine.runs != 1 {
				t.Fatalf("head %d runs %d", s.head(), engine.runs)
			}
		})
	}
}
