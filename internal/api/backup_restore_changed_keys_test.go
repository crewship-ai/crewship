package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// storedKeys is everything about keys that a restore must leave as it is today.
func storedKeys(t *testing.T, db *sql.DB) string {
	t.Helper()
	var all string
	if err := db.QueryRow(`SELECT coalesce((SELECT group_concat(id||encrypted_value||coalesce(token_expires_at,''),'|') FROM (SELECT * FROM credentials ORDER BY id)),'')
		||'#'||coalesce((SELECT group_concat(credential_id||key||coalesce(value,'')||coalesce(encrypted_value,'')||is_secret,'|') FROM (SELECT * FROM credential_fields ORDER BY credential_id,key)),'')
		||'#'||coalesce((SELECT group_concat(id||env_var_name||coalesce(expires_at,'')||coalesce(lease_source,'')||coalesce(lease_issued_at,'')||coalesce(lease_request_id,''),'|') FROM (SELECT * FROM agent_credentials ORDER BY id)),'')`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	return all
}

// restoreAfter makes a workspace backup, lets change happen, loses a crew that
// has nothing to do with keys and restores the backup into the same workspace:
// as a dry run, for real and once more. With refused the restore must stop,
// because access is not what it was. Otherwise it must bring back the crew and
// keep today's keys.
func restoreAfter(t *testing.T, db *sql.DB, ws string, refused bool, change func()) {
	t.Helper()
	var owner string
	if err := db.QueryRow(`SELECT user_id FROM workspace_members WHERE workspace_id=? AND role='OWNER'`, ws).Scan(&owner); err != nil {
		t.Fatalf("owner: %v", err)
	}
	actor := backup.Actor{UserID: owner, Role: "OWNER"}
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('lost-crew',?,'Lost','lost-crew')`, ws)
	recipients, identities := restoreFixtureKeys(t)
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor, Recipients: recipients})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	atBackup := storedKeys(t, db)
	change()
	execOrFatal(t, db, `DELETE FROM crews WHERE id='lost-crew'`)
	today := storedKeys(t, db)
	t.Logf("the change wrote to the keys: %t", today != atBackup)
	for _, dry := range []bool{true, false, false} {
		_, err := restoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Identities: identities, Actor: actor, DryRun: dry})
		switch {
		case refused && !errors.Is(err, backup.ErrCredentialRelationshipConflict):
			t.Errorf("dry run %t: %v, want it refused", dry, err)
		case !refused && err != nil:
			t.Errorf("dry run %t: %v", dry, err)
		}
		if storedKeys(t, db) != today {
			t.Errorf("dry run %t changed today's keys", dry)
		}
		var back bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM crews WHERE id='lost-crew')`).Scan(&back); err != nil || back != (!refused && !dry) {
			t.Errorf("dry run %t: the lost crew is here: %t (%v)", dry, back, err)
		}
	}
}

func TestRestoreAfterAProviderLoginRenewedItself(t *testing.T) {
	for name, tc := range map[string]struct{ renew, remove bool }{
		"nothing changed": {}, "renewed": {renew: true}, "a part was removed": {remove: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPLRig(t)
			expires := time.Now().Add(240 * time.Hour).UTC().Truncate(time.Second)
			var asked int
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked++
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": plFakeJWT(t, "plus", expires), "refresh_token": "rt.synthetic-next", "id_token": "id.synthetic.next", "expires_in": 864000})
			}))
			defer endpoint.Close()
			tokens := providerlogin.NewOpenAIRefresher(endpoint.Client())
			tokens.TokenURL = endpoint.URL
			r.rf.SetTokenRefresher("OPENAI", tokens)
			login := r.seedCodexLogin(t, "codex", time.Minute) // due at once

			restoreAfter(t, r.db, r.wsID, tc.remove, func() {
				if tc.renew {
					r.rf.RefreshDue(context.Background()) // what the server does by itself
					if got := plDecryptColumn(t, r.db, `SELECT encrypted_value FROM credential_fields WHERE credential_id=? AND key='refresh_token'`, login); got != "rt.synthetic-next" || asked != 1 {
						t.Fatalf("the login was not renewed: asked %d times", asked)
					}
				}
				if tc.remove {
					execOrFatal(t, r.db, `DELETE FROM credential_fields WHERE credential_id=? AND key='account_id'`, login)
				}
			})
		})
	}
}

func TestRestoreAfterAFieldOfAKeyChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		field   string
		value   string
		refused bool
	}{
		"nothing changed":        {},
		"it is no longer secret": {field: "region_secret", value: "synthetic-old", refused: true},
		"a secret was replaced":  {field: "region_secret", value: "synthetic-new"},
		"the same secret again":  {field: "region_secret", value: "synthetic-old"},
		"a plain value changed":  {field: "region", value: "eu-west-1"},
		"the field was removed":  {field: "region", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFieldRig(t)
			for _, body := range []map[string]any{{"key": "region_secret", "value": "synthetic-old", "is_secret": true}, {"key": "region", "value": "us-east-1", "is_secret": false}} {
				if rec := r.create(t, body); rec.Code != http.StatusCreated {
					t.Fatalf("field: %d %s", rec.Code, rec.Body)
				}
			}
			restoreAfter(t, r.db, r.wsID, tc.refused, func() {
				if tc.field == "" {
					return
				}
				rec := httptest.NewRecorder()
				if tc.refused && tc.value == "" {
					r.h.Delete(rec, r.req("DELETE", "/", nil, r.credID, tc.field, r.wsID, r.userID, "OWNER"))
				} else {
					r.h.Update(rec, r.req("PUT", "/", map[string]any{"value": tc.value, "is_secret": tc.field == "region_secret" && !tc.refused}, r.credID, tc.field, r.wsID, r.userID, "OWNER"))
				}
				if rec.Code >= 300 {
					t.Fatalf("change the field: %d %s", rec.Code, rec.Body)
				}
			})
		})
	}
}

func TestRestoreAfterATemporaryAccessChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		lease   int // seconds of the access at the time of the backup, 0 is a permanent grant
		then    string
		refused bool
	}{
		"nothing changed":                {lease: 900},
		"it ran out":                     {lease: 1, then: "wait"},
		"it was extended":                {lease: 60, then: "ask", refused: true},
		"it ran out and was given again": {lease: 1, then: "wait and ask", refused: true},
		"a permanent grant got a limit":  {then: "ask", refused: true},
		"it was taken away":              {lease: 900, then: "remove", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			ws, crew, agent, key := seedKeeperFixture(t, db)
			setSecurityLevel(t, db, key, int(keeper.SecurityLevelL3))
			enableAutoLease(t, db, ws, 900)
			execOrFatal(t, db, `INSERT INTO users(id,email) SELECT 'lease-owner','lease-owner@example.test' WHERE NOT EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=? AND role='OWNER')`, ws)
			execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) SELECT 'lease-member',?,id,'OWNER' FROM users WHERE id='lease-owner'`, ws)
			if tc.lease > 0 {
				if _, issued := issueCredentialLease(t.Context(), db, leaseTestLogger(), nil, leaseIssueInput{WorkspaceID: ws, CrewID: crew, AgentID: agent, CredentialID: key, CredentialName: "KEY", SecurityLevel: int(keeper.SecurityLevelL3), Source: leaseSourceEscalationApprove, TTLSeconds: tc.lease}); !issued {
					t.Fatal("no temporary access")
				}
			}
			restoreAfter(t, db, ws, tc.refused, func() {
				switch tc.then {
				case "wait", "wait and ask":
					time.Sleep(2100 * time.Millisecond)
				case "remove":
					execOrFatal(t, db, `DELETE FROM agent_credentials WHERE agent_id=? AND credential_id=?`, agent, key)
				}
				if tc.then == "ask" || tc.then == "wait and ask" {
					before, _, _ := readGrantLease(t, db, agent, key)
					h := NewKeeperHandler(db, "internal-token", allowEvaluator(), leaseTestLogger())
					if w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, WorkspaceID: ws, CredentialID: key, Intent: "deploy"}); w.Code != http.StatusOK {
						t.Fatalf("keeper: %d %s", w.Code, w.Body)
					}
					if after, _, _ := readGrantLease(t, db, agent, key); after == before {
						t.Fatal("Keeper gave no new time")
					}
				}
			})
		})
	}
}
