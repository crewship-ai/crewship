package api

import (
	"encoding/json"
	"testing"
)

// An administrator's webhook works through their role only when it was issued
// before a role stopped being enough.
func TestPageWebhookIssuerRoleCountsOnlyForEarlierWebhooks(t *testing.T) {
	for name, earlier := range map[string]bool{"issued earlier": true, "issued now": false} {
		t.Run(name, func(t *testing.T) {
			h, _, ws, owner, pageID := newInternalPagesFixture(t, "fleet-201")
			pagesSeedUser(t, h, ws, "boss", "boss@example.com", "ADMIN")
			mustExec(t, h.db, `UPDATE page_panels SET producer_kind='script',producer_ref='cron.sh' WHERE page_id=? AND panel_id='sluzby'`, pageID)
			mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'user','boss','produce',?)`, pageID, owner)
			minted := pagesWebhookCreateRaw(t, h, ws, "boss", "ADMIN", "fleet-201", `{"panel":"sluzby","name":"cron"}`)
			var created map[string]any
			if err := json.Unmarshal(minted.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			token := pagesWebhookToken(t, created)
			if earlier {
				// The value every row had when the column was added.
				mustExec(t, h.db, `UPDATE page_webhooks SET issuer_role_counts=(SELECT CAST(dflt_value AS INTEGER) FROM pragma_table_info('page_webhooks') WHERE name='issuer_role_counts')`)
			}
			fire := func() int {
				mustExec(t, h.db, `DELETE FROM page_panel_data`)
				return pagesWebhookFire(t, h, token, mustPagesJSON(t, pagesStatusData())).Code
			}
			if code := fire(); code != 200 {
				t.Fatalf("with the grant: %d", code)
			}
			mustExec(t, h.db, `DELETE FROM page_grants`)
			if code, want := fire(), map[bool]int{true: 200, false: 403}[earlier]; code != want {
				t.Fatalf("after the grant is withdrawn: %d, want %d", code, want)
			}
			mustExec(t, h.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='boss'`)
			if code := fire(); code != 403 {
				t.Fatalf("after the demotion: %d", code)
			}
		})
	}
}
