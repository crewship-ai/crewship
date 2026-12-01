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
				got, err := loadCrewDeliveredEnv(t.Context(), db, "hb-crew")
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
