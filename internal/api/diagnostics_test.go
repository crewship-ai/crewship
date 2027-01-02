package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/crashreport"
)

func TestDiagnosticsInstanceGateAndPreview(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	t.Setenv("CREWSHIP_SENTRY_DSN", "https://private@customer.example/42")
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	seedTestWorkspace(t, db, owner)
	admin := mintTokenFor(t, db, owner, "diagnosticsadmin000000000000")
	wsAdmin := seedRoleMemberToken(t, db, "test-workspace-id", "ws-admin", "ADMIN", "diagnosticsws0000000000000000")
	limited := mintIngressScopedToken(t, db, owner, "diagnosticslimited000000", "agents:read")
	if _, err := db.Exec("INSERT INTO app_settings(key,value,updated_at) VALUES('telemetry_install_id','private-install',datetime('now')),('telemetry_opt_in','1',datetime('now'))"); err != nil {
		t.Fatal(err)
	}
	if err := crashreport.Init(t.Context(), db, "private-build"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(crashreport.Stop)
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	r.SetVersion("nightly-private-build")
	const path = "/api/v1/admin/instance/diagnostics"
	call := func(tok, method, url, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, url, w.Code, want)
		}
		data := w.Body.String()
		if strings.Contains(data, "private") || strings.Contains(data, "customer.example") || (want == 200 && strings.Contains(data, "install_id")) || strings.Contains(data, "ws-admin") || strings.Contains(data, "127.0.0.1") {
			t.Fatal("sensitive content returned")
		}
		if want == 200 && strings.HasPrefix(url, path) && !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("cacheable diagnostics")
		}
		return data
	}
	for token, code := range map[string]int{"": 401, wsAdmin: 403, limited: 403} {
		call(token, "GET", path, "", code)
		call(token, "GET", path+"/preview", "", code)
		call(token, "PUT", path, `{"enabled":true}`, code)
	}
	const settings = "/api/v1/instance/settings"
	call(wsAdmin, "GET", settings+"?workspace_id=test-workspace-id", "", 403)
	if strings.Contains(call(admin, "GET", settings+"?workspace_id=test-workspace-id", "", 200), "telemetry_") {
		t.Fatal("diagnostics exposed in generic settings")
	}
	for _, key := range []string{"telemetry_install_id", "telemetry_opt_in"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			call(admin, method, settings+"/"+key+"?workspace_id=test-workspace-id", `{"value":"1"}`, 403)
		}
	}
	status := call(admin, "GET", path, "", 200)
	if !strings.Contains(status, "reconfirm") || !strings.Contains(status, `"active":false`) {
		t.Fatal(status)
	}
	for _, body := range []string{"{}", `{"enabled":null}`, `{"enabled":"yes"}`, `{"enabled":true}{}`, `{"enabled":false,"enabled":true}`, `{"enabled":true,"dsn":"untrusted"}`} {
		call(admin, "PUT", path, body, 400)
	}
	const sentinel = "synthetic-diagnostics-marker"
	crashreport.RecordPanic("GET /api/v1/agents/private-path?password=" + sentinel)
	var out struct {
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal([]byte(call(admin, "GET", path+"/preview", "", 200)), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Preview, sentinel) {
		t.Fatal("diagnostics export included a password from the panic route")
	}
	var got supportBundle
	dec := json.NewDecoder(strings.NewReader(out.Preview))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil || got.Version != "custom" || got.Schema != 1 || got.Panics["agents"] != 1 || got.Database != "responding" || len(got.Excluded) == 0 || len(got.Codes) == 0 {
		t.Fatal("unexpected preview", err)
	}
	for _, enabled := range []string{"true", "false"} {
		data := call(admin, "PUT", path, `{"enabled":`+enabled+"}", 200)
		if !strings.Contains(data, `"active":`+enabled) {
			t.Fatal(data)
		}
	}
	t.Setenv("CREWSHIP_SENTRY_DSN", "")
	call(admin, "PUT", path, `{"enabled":true}`, 400)
}
