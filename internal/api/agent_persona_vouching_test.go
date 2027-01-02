package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Every persona change renews the revision that is part of the affected
// agents' setup, so schedules and webhook keys vouched for before it stop.
func TestPersonaChangeRenewsItsRevision(t *testing.T) {
	r := newPersonaTestRig(t)
	mustExec(t, r.h.db, `INSERT INTO agents(id,workspace_id,crew_id,slug,name) VALUES('a2','ws1','crew1','bob','Bob')`)
	content := map[string]string{"content": "Calm."}
	for _, tc := range []struct {
		name   string
		do     func(http.ResponseWriter, *http.Request)
		method string
		both   bool
	}{
		{"agent", r.h.PutAgentPersona, http.MethodPut, false},
		{"agent reset", r.h.DeleteAgentPersona, http.MethodDelete, false},
		{"crew", r.h.PutCrewPersona, http.MethodPut, true},
		{"crew reset", r.h.DeleteCrewPersona, http.MethodDelete, true},
	} {
		mustExec(t, r.h.db, `UPDATE agents SET persona_revision='saved'`)
		w := httptest.NewRecorder()
		tc.do(w, r.authedReq(t, tc.method, "/", content))
		if w.Code >= 300 {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body)
		}
		var one, two string
		if err := r.h.db.QueryRow(`SELECT (SELECT persona_revision FROM agents WHERE id='a1'),(SELECT persona_revision FROM agents WHERE id='a2')`).Scan(&one, &two); err != nil {
			t.Fatal(err)
		}
		if one == "saved" || (two != "saved") != tc.both {
			t.Fatalf("%s left %q and %q", tc.name, one, two)
		}
	}
}
