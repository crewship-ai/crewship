package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper"
)

const postUpdateMarker = "synthetic-vault-value-for-acceptance"
const postUpdateInternal = "fixture-internal-only"

// Run the public and internal APIs on loopback with a migrated test database.
// Never include response bodies or credentials in failure messages.
type postUpdateCall func(*testing.T, string, string, string, any, int, any)

func postUpdateHTTP(t *testing.T, r *Router) (postUpdateCall, func()) {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return func(t *testing.T, method, path, token string, body any, status int, out any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/api/v1/"+path+"?workspace_id=test-workspace-id", &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "internal/") {
			req.Header.Set("X-Internal-Token", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(postUpdateMarker)) {
			t.Fatalf("%s exposed the fixture value", path)
		}
		if resp.StatusCode != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, resp.StatusCode, status)
		}
		if out != nil && json.Unmarshal(data, out) != nil {
			t.Fatalf("invalid response for %s", path)
		}
	}, srv.Close
}

func postUpdateSecret(name string) map[string]string {
	return map[string]string{"name": name, "type": "SECRET", "scope": "WORKSPACE", "value": postUpdateMarker}
}

func TestPostUpdateVault(t *testing.T) {
	db := setupTestDB(t)
	setTestEncryptionKey(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	seedCrew(t, db, "vault-crew", ws, "Fixture", "fixture")
	seedAgent(t, db, "vault-agent", ws, "vault-crew", "Worker", "worker")
	tok := mintTokenFor(t, db, owner, "vaultowner0000000000000000")
	start := func() (postUpdateCall, func(), *mockContainerExec) {
		gk := &mockEvaluator{resp: keeper.GatekeeperResponse{Decision: string(keeper.DecisionAllow), Reason: "fixture approved", RiskScore: 1}}
		ctr := &mockContainerExec{output: "ready " + postUpdateMarker, execID: "fixture-exec"}
		r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
			WithInternalToken(postUpdateInternal), WithKeeperGatekeeper(gk),
			WithKeeperContainer(ctr), WithKeeperSecrets(&mockSecretGetter{secrets: map[string]string{}}))
		if err != nil {
			t.Fatal(err)
		}
		call, closeServer := postUpdateHTTP(t, r)
		return call, closeServer, ctr
	}
	call, closeServer, ctr := start()
	var created credentialResponse
	call(t, "POST", "credentials", tok, postUpdateSecret("VAULT_SAMPLE"), http.StatusCreated, &created)
	if created.ID == "" || created.Status != "ACTIVE" {
		t.Fatal("missing active credential")
	}
	path := "credentials/" + created.ID
	var saved credentialResponse
	call(t, "GET", path, tok, nil, http.StatusOK, &saved)
	if saved.ID != created.ID || saved.Name != "VAULT_SAMPLE" || saved.Sensitivity != SensitivityStandard {
		t.Fatal("standard credential metadata did not survive storage")
	}
	var encrypted string
	if err := db.QueryRow("SELECT encrypted_value FROM credentials WHERE id=?", created.ID).Scan(&encrypted); err != nil || encrypted == "" || strings.Contains(encrypted, postUpdateMarker) {
		t.Fatal("expected encrypted storage")
	}
	call(t, "POST", "agents/vault-agent/credentials", tok, map[string]string{"credential_id": created.ID, "env_var_name": "VAULT_SAMPLE"}, http.StatusCreated, nil)
	// An empty boot store forces Keeper to use the newly persisted vault row.
	use := keeperExecuteBody{RequestingAgentID: "vault-agent", RequestingCrewID: "vault-crew", WorkspaceID: ws, CredentialID: created.ID, Intent: "check fixture status", Command: "redis-cli ping", EnvVar: "VAULT_SAMPLE", ContainerID: "test-container"}
	var result keeper.ExecuteResult
	call(t, "POST", "internal/keeper/execute", postUpdateInternal, use, http.StatusOK, &result)
	call(t, "PUT", path+"/sensitivity", tok, map[string]string{"sensitivity": SensitivitySealed}, http.StatusOK, nil)
	closeServer()
	if result.Decision != keeper.DecisionAllow || result.ExitCode != 0 || !strings.Contains(result.Output, "ready") || !slices.Contains(ctr.lastExecEnv, "VAULT_SAMPLE="+postUpdateMarker) {
		t.Fatal("approved use did not deliver the stored value to the simulated execution")
	}
	// Restart the HTTP fixture with the same database. The identical command
	// must reach the persisted SEALED policy, outside the prior server's retry cache.
	call, closeServer, ctr = start()
	var sealed credentialResponse
	call(t, "GET", path, tok, nil, http.StatusOK, &sealed)
	if sealed.ID != created.ID || sealed.Sensitivity != SensitivitySealed {
		t.Fatal("sealed classification did not persist")
	}
	call(t, "POST", "internal/keeper/execute", postUpdateInternal, use, http.StatusForbidden, nil)
	closeServer()
	if len(ctr.lastExecEnv) != 0 || ctr.lastExecContainerID != "" {
		t.Fatal("sealed credential reached execution")
	}
	rows := deliveryAuditRows(t, db, created.ID)
	if len(rows) == 0 || rows[len(rows)-1]["outcome"] != "refused" {
		t.Fatal("missing delivery refusal audit")
	}
}

func TestPostUpdateRoles(t *testing.T) {
	db := setupTestDB(t)
	setTestEncryptionKey(t)
	ws := seedTestWorkspace(t, db, seedTestUser(t, db))
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	call, _ := postUpdateHTTP(t, r)
	for _, tc := range []struct {
		name, role string
		caps       []string
		want       int
	}{
		{"admin", "ADMIN", []string{"chat"}, http.StatusCreated},
		{"manager", "MANAGER", []string{"chat"}, http.StatusCreated},
		{"granted", "MEMBER", []string{"chat", "credential.create"}, http.StatusCreated},
		{"limited", "MEMBER", []string{"chat"}, http.StatusForbidden},
		{"viewer", "VIEWER", []string{"chat"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "fixture-" + tc.name
			tok := seedRoleMemberToken(t, db, ws, id, tc.role, tc.name+"000000000000000000000000")
			raw, err := json.Marshal(tc.caps)
			if err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, db, "UPDATE workspace_members SET capabilities=? WHERE workspace_id=? AND user_id=?", string(raw), ws, id)
			InvalidateCapabilityCache(ws, id)
			var memberships []workspaceResponse
			call(t, "GET", "workspaces", tok, nil, http.StatusOK, &memberships)
			if len(memberships) != 1 || memberships[0].CurrentUserRole == nil || *memberships[0].CurrentUserRole != tc.role || !slices.Equal(memberships[0].CurrentUserCapabilities, tc.caps) {
				t.Fatal("workspace did not report the explicit membership")
			}
			name := "SAMPLE_" + strings.ToUpper(tc.name)
			call(t, "POST", "credentials", tok, postUpdateSecret(name), tc.want, nil)
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM credentials WHERE name=? AND workspace_id=?", name, ws).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if tc.want == http.StatusCreated && count != 1 || tc.want == http.StatusForbidden && count != 0 {
				t.Fatal("stored row count disagrees with access decision")
			}
		})
	}
}
