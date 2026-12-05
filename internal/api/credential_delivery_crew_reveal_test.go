package api

import "testing"

// A credential that nobody may reveal must not reach a service's environment
// through either arm of the crew delivery set.
func TestCrewDeliveredEnvWithholdsHandleOnlyAndSealed(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		deliver   bool
	}{
		{"standard", `sensitivity = 'STANDARD'`, true},
		{"restricted", `sensitivity = 'RESTRICTED'`, true},
		{"sealed", `sensitivity = 'SEALED'`, false},
		{"handle only", `handle_only = 1`, false},
	} {
		for _, arm := range []string{"link", "binding"} {
			t.Run(tc.name+"/"+arm, func(t *testing.T) {
				db, wsID, _ := seedHostBoundRig(t, "free", "", "")
				execOrFatal(t, db, `UPDATE credentials SET `+tc.set+` WHERE id = 'hb-cred'`)
				if arm == "link" {
					execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('hb-cred', 'hb-crew')`)
				} else {
					execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('hb-bind', ?, 'hb-cred', 'GH_TOKEN', 'CREW', 'hb-crew')`, wsID)
				}
				got, err := loadCrewDeliveredEnv(t.Context(), db, "hb-crew", map[string]bool{"GH_TOKEN": true})
				if err != nil {
					t.Fatal(err)
				}
				if has := got["GH_TOKEN"] != ""; has != tc.deliver {
					t.Fatalf("delivered = %v, want %v", has, tc.deliver)
				}
			})
		}
	}
}

// A withheld credential keeps its env-var name, as a host-bound one does: a
// lower-ranked credential must not take the slot and hand the service a
// different secret under the same name.
func TestCrewDeliveredEnvWithheldCredentialKeepsItsSlot(t *testing.T) {
	for _, set := range []string{`sensitivity = 'SEALED'`, `handle_only = 1`} {
		t.Run(set, func(t *testing.T) {
			db, wsID, userID := seedHostBoundRig(t, "free", "", "")
			execOrFatal(t, db, `UPDATE credentials SET `+set+` WHERE id = 'hb-cred'`)
			execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('hb-bind', ?, 'hb-cred', 'DEPLOY_TOKEN', 'CREW', 'hb-crew')`, wsID)

			// A crew link whose credential name is the same env var.
			seedCredentialEnc(t, db, wsID, userID, "hb-link", "DEPLOY_TOKEN", "link-value")
			execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('hb-link', 'hb-crew')`)
			// A workspace binding of the same slot, outranked by the crew one.
			seedCredentialEnc(t, db, wsID, userID, "hb-ws", "WS_DEPLOY", "workspace-value")
			execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope) VALUES ('hb-ws-bind', ?, 'hb-ws', 'DEPLOY_TOKEN', 'WORKSPACE')`, wsID)

			got, err := loadCrewDeliveredEnv(t.Context(), db, "hb-crew", map[string]bool{"DEPLOY_TOKEN": true})
			if err != nil {
				t.Fatal(err)
			}
			if v, ok := got["DEPLOY_TOKEN"]; ok {
				t.Fatalf("DEPLOY_TOKEN = %q, want the slot left empty", v)
			}
		})
	}
}
