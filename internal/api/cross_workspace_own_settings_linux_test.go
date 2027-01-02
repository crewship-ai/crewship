package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Settings that go by a name and not by an id: the same name is set for both,
// and changing or removing one's own leaves the row of the other as it was.
func TestOwnSettingsLeaveTheOthersAlone(t *testing.T) {
	root := t.TempDir()
	db := sweepDB(t, root)
	a, b := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	r := sweepRouter(t, db, root)
	const flag = "artifact_projects"
	send := func(ten *fenceTenant, method, path, body string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/"+path+"?workspace_id="+ten.wsID, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ten.token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code/100 != 2 {
			t.Fatalf("%s %s by %s: %d %s", method, path, ten.tag, rr.Code, rr.Body)
		}
	}
	rows := func(ten *fenceTenant) string {
		t.Helper()
		var out string
		if err := db.QueryRow(`SELECT (SELECT json_group_array(json_array(id,pref_key,pref_value,updated_at)) FROM user_preferences WHERE user_id=?)
			||(SELECT json_group_array(json_array(id,flag_id,enabled,created_at)) FROM feature_flag_overrides WHERE workspace_id=?)`, ten.userID, ten.wsID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, ten := range []*fenceTenant{a, b} {
		send(ten, "PUT", "me/preferences/sidebar", `"first-`+ten.tag+`"`)
		send(ten, "PUT", "feature-flags/"+flag+"/override", `{"enabled":true}`)
	}
	theirs, mine := rows(b), rows(a)
	if !strings.Contains(theirs, "first-b") || strings.Contains(theirs, "first-a") {
		t.Fatalf("the rows of b: %s", theirs)
	}
	for _, step := range []struct{ method, path, body string }{
		{"PUT", "me/preferences/sidebar", `"second"`},
		{"PUT", "feature-flags/" + flag + "/override", `{"enabled":false}`},
		{"DELETE", "me/preferences/sidebar", ""},
		{"DELETE", "feature-flags/" + flag + "/override", ""},
	} {
		send(a, step.method, step.path, step.body)
		now := rows(a)
		if now == mine {
			t.Errorf("%s %s changed nothing of the caller's own", step.method, step.path)
		}
		mine = now
		if after := rows(b); after != theirs {
			t.Errorf("%s %s changed the other's\n- %s\n+ %s", step.method, step.path, theirs, after)
		}
	}
}

// A fact kept about a person goes by its name too. Two people in two
// workspaces have the same one; forgetting it touches one record.
func TestForgottenFactIsOnlyOnesOwn(t *testing.T) {
	mine := peerTestSetup(t)
	mustExec(t, mine.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws2','W2','w2')`)
	mustExec(t, mine.db, `INSERT INTO crews(id,workspace_id,name,slug,network_mode,allowed_domains) VALUES('crew2','ws2','C2','c2','free','[]')`)
	other := *mine
	other.userID, other.wsID, other.crewID = "u2", "ws2", "crew2"
	facts := "- role: runs the platform team\n- timezone: UTC+1"
	for _, person := range []*peerTestRig{mine, &other} {
		person.seedUserModel(t, person.userID, facts)
		seedUserModelProvenance(t, person, person.userID, [3]string{"timezone", "I'm on UTC+1", "msg-" + person.userID})
	}
	state := func(person *peerTestRig) string {
		t.Helper()
		var rows string
		if err := person.db.QueryRow(`SELECT (SELECT json_group_array(json_array(id,bytes,updated_at)) FROM user_models WHERE user_id=? AND workspace_id=?)
			||(SELECT json_group_array(json_array(id,key,value,quote)) FROM user_model_provenance WHERE user_id=? AND workspace_id=?)`,
			person.userID, person.wsID, person.userID, person.wsID).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return person.userModelOnDisk(t, person.userID) + rows
	}
	theirs := state(&other)
	if !strings.Contains(theirs, "timezone") {
		t.Fatalf("the other has nothing to lose: %s", theirs)
	}
	forget := func(person *peerTestRig) int {
		rec := httptest.NewRecorder()
		mine.privacy.ForgetUserModelFact(rec, person.req(t, http.MethodDelete, "", map[string]string{"key": "timezone"}))
		return rec.Code
	}
	// The own name in the other's workspace finds nothing there.
	visitor := other
	visitor.userID = mine.userID
	if code := forget(&visitor); code != http.StatusNotFound {
		t.Errorf("in the other's workspace: %d", code)
	}
	if code := forget(mine); code != http.StatusOK || strings.Contains(state(mine), "timezone") {
		t.Errorf("the own fact: %d %s", code, state(mine))
	}
	if after := state(&other); after != theirs {
		t.Errorf("the other's record changed\n- %s\n+ %s", theirs, after)
	}
	if code := forget(&other); code != http.StatusOK {
		t.Errorf("the other forgets their own: %d", code)
	}
}
