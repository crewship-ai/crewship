package api

import (
	"net/http"
	"testing"
)

func TestDemoScenarioAuthority(t *testing.T) {
	f := newInstanceFixture(t)
	env := map[string]string{"CREWSHIP_ENV": "dev", "CREWSHIP_DEMO_SCENARIOS": "1", "CREWSHIP_DEMO_WORKSPACE_ID": "ws-old"}
	configure := func() {
		t.Helper()
		var err error
		f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithDemoScenarioEnvironment(func(k string) string { return env[k] }))
		if err != nil {
			t.Fatal(err)
		}
	}
	path := demoScenarioPath + "?workspace_id=ws-old"
	const valid = `{"key":"custom","version":1}`
	for _, tc := range []struct{ k, v string }{{"CREWSHIP_ENV", ""}, {"CREWSHIP_ENV", "production"}, {"CREWSHIP_ENV", "staging"}, {"CREWSHIP_DEMO_SCENARIOS", "0"}, {"CREWSHIP_DEMO_WORKSPACE_ID", ""}} {
		old := env[tc.k]
		env[tc.k] = tc.v
		configure()
		wantCode(t, f.do(f.boss, http.MethodPost, path, valid), 404, tc.k+"="+tc.v)
		env[tc.k] = old
	}
	configure()
	wantCode(t, f.do(f.wsAdmin, "POST", path, valid), 403, "workspace admin")
	carol := mintTokenFor(t, f.db, "carol", "scenarioauthoritycarol000000000")
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", valid), 404, "owner of another workspace")
	for _, body := range []string{`{"key":"custom","version":2}`, `{"key":"custom","version":1,"actor":"boss"}`, valid + valid, `{"key":"unknown","version":1}`} {
		wantCode(t, f.do(f.boss, "POST", path, body), 400, "invalid scenario input")
	}
	for _, tc := range []struct {
		scopes, key string
		want        int
	}{
		{`["workspace:admin"]`, "custom", 200},
		{`["agents:write"]`, "custom", 403},
		{`["workspace:admin"]`, "system_notice", 403},
		{`["instance:admin","workspace:admin"]`, "system_notice", 200},
	} {
		if _, err := f.db.Exec("UPDATE cli_tokens SET scopes=? WHERE user_id='boss'", tc.scopes); err != nil {
			t.Fatal(err)
		}
		wantCode(t, f.do(f.boss, "POST", path, `{"key":"`+tc.key+`","version":1}`), tc.want, tc.scopes)
	}
	env["CREWSHIP_DEMO_WORKSPACE_ID"] = "ws-new"
	configure()
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", `{"key":"backup_incident","version":1}`), 403, "instance scenario requires instance administrator")
	wantCode(t, f.do(carol, "POST", demoScenarioPath+"?workspace_id=ws-new", valid), 200, "owner scenario")
}
