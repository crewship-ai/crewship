package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// credSecMember seeds a workspace member with an explicit capability set.
func credSecMember(t *testing.T, db *sql.DB, wsID, userID, role, caps string) {
	t.Helper()
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, 'T')`, userID, userID+"@x")
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, capabilities) VALUES (?, ?, ?, ?, ?)`,
		"m-"+userID, wsID, userID, role, caps)
	InvalidateCapabilityCache(wsID, userID)
}

func credSecCall(t *testing.T, handle http.HandlerFunc, method, credID, userID, wsID, role string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/x", bytes.NewReader(raw))
	req.SetPathValue("credentialId", credID)
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: userID}), wsID, role))
	rr := httptest.NewRecorder()
	handle(rr, req)
	return rr
}

// A rotate that names a new endpoint host may not carry the stored token or
// headers over to it: the caller must send those again.
func TestRotate_EndpointNewHostNeedsItsOwnSecret(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	credSecMember(t, db, wsID, "u-oncall", "MEMBER", `["chat","credential.rotate"]`)
	h := NewCredentialHandler(db, quietLogger())

	const withBoth = `{"baseURL":"https://llm.example.com/v1","apiKey":"tok-stored","headers":{"X-Key":"hdr-stored"}}`
	const withToken = `{"baseURL":"https://llm.example.com/v1","apiKey":"tok-stored"}`
	cases := []struct {
		name, role, stored string
		body               map[string]any
		want               int
	}{
		{"new host only", "MEMBER", withToken, map[string]any{"endpoint_base_url": "https://other.example.net/v1"}, 400},
		{"new host only, owner", "OWNER", withToken, map[string]any{"endpoint_base_url": "https://other.example.net/v1"}, 400},
		{"new port", "MEMBER", withToken, map[string]any{"endpoint_base_url": "https://llm.example.com:8443/v1"}, 400},
		{"plain http on the same host", "MEMBER", withToken, map[string]any{"endpoint_base_url": "http://llm.example.com/v1"}, 400},
		{"new host and token, headers kept", "MEMBER", withBoth, map[string]any{"endpoint_base_url": "https://other.example.net/v1", "endpoint_auth_token": "tok-new"}, 400},
		{"new host and headers, token kept", "MEMBER", withBoth, map[string]any{"endpoint_base_url": "https://other.example.net/v1", "endpoint_headers": map[string]string{"X-Key": "n"}}, 400},
		{"new host with everything sent", "MEMBER", withBoth, map[string]any{"endpoint_base_url": "https://other.example.net/v1", "endpoint_auth_token": "tok-new", "endpoint_headers": map[string]string{"X-Key": "n"}}, 200},
		{"new host, token sent, none other stored", "MEMBER", withToken, map[string]any{"endpoint_base_url": "https://other.example.net/v1", "endpoint_auth_token": "tok-new"}, 200},
		{"new path on the same host", "MEMBER", withBoth, map[string]any{"endpoint_base_url": "https://LLM.example.com:443/v2"}, 200},
		{"no stored secret", "MEMBER", "https://llm.example.com/v1", map[string]any{"endpoint_base_url": "https://other.example.net/v1"}, 200},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			credID := "ep-dest-" + string(rune('a'+i))
			seedEndpointCred(t, db, credID, wsID, ownerID, tc.stored)
			user := "u-oncall"
			if tc.role == "OWNER" {
				user = ownerID
			}
			rr := credSecCall(t, h.Rotate, "POST", credID, user, wsID, tc.role, tc.body)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
			var enc string
			if err := db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = ?`, credID).Scan(&enc); err != nil {
				t.Fatal(err)
			}
			got, err := encryption.Decrypt(enc)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 400 && got != tc.stored {
				t.Fatal("a refused rotate changed the stored value")
			}
			if strings.Contains(got, "other.example.net") && strings.Contains(got, "-stored") {
				t.Fatal("a stored secret was attached to the new host")
			}
			if strings.Contains(rr.Body.String(), "-stored") {
				t.Fatal("the response carries the stored secret")
			}
		})
	}
}

// A MANAGER sees every ordinary credential's metadata but may use only those
// of their own crews. PATCH must not let them extend that reach themselves.
func TestUpdate_ManagerCannotWidenAudienceOutsideOwnCrews(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	credSecMember(t, db, wsID, "u-mgr", "MANAGER", `["chat"]`)
	for _, c := range []string{"crew-pay", "crew-mine"} {
		execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, ?, ?)`, c, wsID, c, c)
	}
	execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-1', 'crew-mine', 'u-mgr')`)
	h := NewCredentialHandler(db, quietLogger())

	cases := []struct {
		name, role, crew string
		body             map[string]any
		want             int
	}{
		{"foreign: add own crew", "MANAGER", "crew-pay", map[string]any{"crew_ids": []string{"crew-pay", "crew-mine"}}, 403},
		{"foreign: replace with own crew", "MANAGER", "crew-pay", map[string]any{"crew_ids": []string{"crew-mine"}}, 403},
		{"foreign: legacy crew_id", "MANAGER", "crew-pay", map[string]any{"crew_id": "crew-mine"}, 403},
		{"foreign: clear crews", "MANAGER", "crew-pay", map[string]any{"crew_ids": []string{}}, 403},
		{"foreign: scope alone", "MANAGER", "crew-pay", map[string]any{"scope": "WORKSPACE"}, 403},
		{"foreign: security level", "MANAGER", "crew-pay", map[string]any{"security_level": 3}, 403},
		{"foreign: type", "MANAGER", "crew-pay", map[string]any{"type": "API_KEY"}, 403},
		{"own: type", "MANAGER", "crew-mine", map[string]any{"type": "API_KEY"}, 200},
		{"admin: type", "ADMIN", "crew-pay", map[string]any{"type": "API_KEY"}, 200},
		{"foreign: unchanged type sent back", "MANAGER", "crew-pay", map[string]any{"type": "SECRET", "description": "d"}, 200},
		{"own: security level", "MANAGER", "crew-mine", map[string]any{"security_level": 3}, 200},
		{"admin: security level", "ADMIN", "crew-pay", map[string]any{"security_level": 3}, 200},
		{"foreign: unchanged level sent back", "MANAGER", "crew-pay", map[string]any{"security_level": 1, "description": "d"}, 200},
		{"foreign: unchanged crews sent back", "MANAGER", "crew-pay", map[string]any{"scope": "CREW", "crew_ids": []string{"crew-pay"}, "description": "d"}, 200},
		{"foreign: other fields", "MANAGER", "crew-pay", map[string]any{"description": "d"}, 200},
		{"own: share further", "MANAGER", "crew-mine", map[string]any{"crew_ids": []string{"crew-mine", "crew-pay"}}, 200},
		{"admin: any", "ADMIN", "crew-pay", map[string]any{"crew_ids": []string{"crew-mine"}}, 200},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			credID := "aud-" + string(rune('a'+i))
			seedCredentialEnc(t, db, wsID, ownerID, credID, "KEY_"+strings.ToUpper(string(rune('a'+i))), "v")
			execOrFatal(t, db, `UPDATE credentials SET scope = 'CREW', type = 'SECRET', crew_id = ? WHERE id = ?`, tc.crew, credID)
			execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, ?)`, credID, tc.crew)
			user := "u-mgr"
			if tc.role == "ADMIN" {
				user = ownerID
			}
			rr := credSecCall(t, h.Update, "PATCH", credID, user, wsID, tc.role, tc.body)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
			var scope, typ, crews string
			var level int
			if err := db.QueryRow(`SELECT scope, type, COALESCE(security_level, 1), (SELECT COALESCE(group_concat(crew_id), '') FROM credential_crews WHERE credential_id = c.id)
				FROM credentials c WHERE id = ?`, credID).Scan(&scope, &typ, &level, &crews); err != nil {
				t.Fatal(err)
			}
			if tc.want == 403 && (scope != "CREW" || crews != tc.crew || level != 1 || typ != "SECRET") {
				t.Fatalf("refused change was applied: scope=%s type=%s crews=%s level=%d", scope, typ, crews, level)
			}
		})
	}
}

// credential.create lets a member add credentials. It does not let them put
// their own account behind an OAuth credential somebody else set up.
func TestOAuthFlow_CreateCapabilityReachesOwnCredentialOnly(t *testing.T) {
	h, db, ownerID, wsID := covOAuthRig(t)
	credSecMember(t, db, wsID, "u-creator", "MEMBER", `["chat","credential.create"]`)
	credSecMember(t, db, wsID, "u-mgr2", "MANAGER", `["chat"]`)
	covSeedOAuthCred(t, db, wsID, ownerID, "oa-owner", "https://idp.example.com/authorize", "://bad")
	covSeedOAuthCred(t, db, wsID, "u-creator", "oa-own", "https://idp.example.com/authorize", "://bad")

	call := func(handle http.HandlerFunc, user, role, cred string) int {
		return credSecCall(t, handle, "POST", "", user, wsID, role, map[string]any{
			"credential_id": cred, "code": "c", "code_verifier": "v"}).Code
	}
	if got := call(h.Exchange, "u-creator", "MEMBER", "oa-owner"); got != http.StatusNotFound {
		t.Errorf("exchange on another person's credential = %d, want 404", got)
	}
	if got := call(h.Initiate, "u-creator", "MEMBER", "oa-owner"); got != http.StatusNotFound {
		t.Errorf("initiate on another person's credential = %d, want 404", got)
	}
	if got := call(h.Loopback, "u-creator", "MEMBER", "oa-owner"); got != http.StatusNotFound {
		t.Errorf("loopback on another person's credential = %d, want 404", got)
	}
	// Past the ownership check the bad token URL fails the exchange (502).
	if got := call(h.Exchange, "u-creator", "MEMBER", "oa-own"); got != http.StatusBadGateway {
		t.Errorf("exchange on own credential = %d, want 502", got)
	}
	if got := call(h.Initiate, "u-creator", "MEMBER", "oa-own"); got != http.StatusOK {
		t.Errorf("initiate on own credential = %d, want 200", got)
	}
	if got := call(h.Initiate, "u-mgr2", "MANAGER", "oa-owner"); got != http.StatusOK {
		t.Errorf("manager initiate = %d, want 200", got)
	}
}

// A token bound to a workspace or crew lives in a container. It gets metadata
// only, whatever address the request appears to come from, and cannot write.
func TestInternalCredentials_BoundTokenGetsNoValuesAndNoWrites(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	h, ids := seedScope(t)
	enc, err := encryption.Encrypt("tok-stored")
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `UPDATE credentials SET encrypted_value = ?, status = 'ACTIVE' WHERE workspace_id = ?`, enc, ids.wsA)
	var credID string
	if err := h.db.QueryRow(`SELECT id FROM credentials WHERE workspace_id = ? LIMIT 1`, ids.wsA).Scan(&credID); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{
		"workspace": internaltoken.DeriveWorkspaceToken(scopeMaster, ids.wsA),
		"crew":      internaltoken.DeriveCrewToken(scopeMaster, ids.wsA, ids.crewA),
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/x?include_values=true", nil)
			req.RemoteAddr = "127.0.0.1:5555"
			req.Header.Set("X-Internal-Token", token)
			rr := httptest.NewRecorder()
			h.requireInternal(http.HandlerFunc(h.ListCredentials)).ServeHTTP(rr, req)
			if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "tok-stored") {
				t.Fatalf("status = %d, value present = %v", rr.Code, strings.Contains(rr.Body.String(), "tok-stored"))
			}

			req = httptest.NewRequest("PATCH", "/x", strings.NewReader(`{"status":"ACTIVE","access_token":"replaced"}`))
			req.RemoteAddr = "127.0.0.1:5555"
			req.Header.Set("X-Internal-Token", token)
			req.SetPathValue("credentialId", credID)
			rr = httptest.NewRecorder()
			h.requireInternal(http.HandlerFunc(h.UpdateCredentialStatus)).ServeHTTP(rr, req)
			want := map[string]int{"workspace": http.StatusNotFound, "crew": http.StatusForbidden}[name]
			if rr.Code != want {
				t.Fatalf("bound-token write: status = %d, want %d", rr.Code, want)
			}
			var stored string
			if err := h.db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = ?`, credID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != enc {
				t.Fatal("bound token replaced the stored value")
			}
		})
	}
}

// Who receives a credential, under which tier, and its secret fields change
// what an agent gets just as a rotation does, so each leaves a timeline event
// that names the actor and carries no value.
func TestCredentialAccessChangesAreAudited(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-1', ?, 'c', 'c')`, wsID)
	execOrFatal(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('ag-1', ?, 'crew-1', 'a', 'a')`, wsID)
	seedCredentialEnc(t, db, wsID, ownerID, "cred-1", "KEY_1", "stored-value")
	creds := NewCredentialHandler(db, quietLogger())
	fields := NewCredentialFieldHandler(db, quietLogger())
	binds := NewCredentialBindingHandler(db, quietLogger())
	agents := NewAgentHandler(db, quietLogger())

	last := func(event, action string) {
		t.Helper()
		var meta string
		if err := db.QueryRow(`SELECT COALESCE(metadata_json, '') FROM credential_audit
			WHERE credential_id = 'cred-1' AND event_type = ? AND json_extract(metadata_json, '$.action') = ?`, event, action).Scan(&meta); err != nil {
			t.Errorf("%s/%s: no audit event: %v", event, action, err)
			return
		}
		if !strings.Contains(meta, `"changed_by":"`+ownerID+`"`) || strings.Contains(meta, "stored-value") || strings.Contains(meta, "field-value") {
			t.Errorf("%s/%s: metadata = %s", event, action, meta)
		}
	}
	call := func(handle http.HandlerFunc, method string, path map[string]string, body map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/x", bytes.NewReader(raw))
		for k, v := range path {
			req.SetPathValue(k, v)
		}
		req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: ownerID}), wsID, "OWNER"))
		rr := httptest.NewRecorder()
		handle(rr, req)
		if rr.Code >= 300 {
			t.Fatalf("%s %v: %d %s", method, path, rr.Code, rr.Body.String())
		}
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	cred := map[string]string{"credentialId": "cred-1"}

	call(creds.Update, "PATCH", cred, map[string]any{"description": "d"})
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM credential_audit WHERE event_type = 'ACCESS_CHANGED'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a description edit recorded an access change: n=%d err=%v", n, err)
	}
	call(creds.Update, "PATCH", cred, map[string]any{"crew_ids": []string{"crew-1"}, "security_level": 3})
	last("ACCESS_CHANGED", "updated")

	b := call(binds.Create, "POST", nil, map[string]any{"credential_id": "cred-1", "scope": "CREW", "crew_id": "crew-1", "slot": "KEY_B"})
	last("ACCESS_CHANGED", "bound")
	call(binds.Delete, "DELETE", map[string]string{"bindingId": b["id"].(string)}, nil)
	last("ACCESS_CHANGED", "unbound")

	a := call(agents.AddCredential, "POST", map[string]string{"agentId": "ag-1"}, map[string]any{"credential_id": "cred-1", "env_var_name": "KEY_A"})
	last("ACCESS_CHANGED", "assigned")
	call(agents.RemoveCredential, "DELETE", map[string]string{"agentId": "ag-1", "assignmentId": a["id"].(string)}, nil)
	last("ACCESS_CHANGED", "unassigned")

	call(fields.Create, "POST", cred, map[string]any{"key": "extra", "value": "field-value"})
	last("FIELD_CHANGED", "created")
	fk := map[string]string{"credentialId": "cred-1", "fieldKey": "extra"}
	call(fields.Update, "PUT", fk, map[string]any{"value": "field-value-2"})
	last("FIELD_CHANGED", "updated")
	call(fields.Delete, "DELETE", fk, nil)
	last("FIELD_CHANGED", "deleted")
}
