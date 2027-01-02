package api

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A workspace role alone neither pushes data into somebody else's panel nor
// issues a webhook that would; Edit alone does not either, a produce grant
// does. A webhook an administrator already has keeps working.
func TestAdministratorProducesByHandLikeAnybodyElse(t *testing.T) {
	for _, role := range []string{"OWNER", "ADMIN"} {
		for _, tc := range []struct {
			grant        string
			push, issued int
		}{{"", 403, 403}, {"write", 403, 403}, {"produce", 200, 201}} {
			t.Run(role+"/"+tc.grant, func(t *testing.T) {
				h, _, _, ws, _ := newPagesFixture(t)
				pageAuthorityUser(t, h.db, ws, "author", "MANAGER")
				pageAuthorityUser(t, h.db, ws, "manager", role)
				pagesCreateFrom(t, h, ws, "author", pagesWebhookSpecBody("theirs"))
				if tc.grant != "" {
					mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) SELECT id,'user','manager',?,'author' FROM pages WHERE slug='theirs'`, tc.grant)
				}
				push := func(user, role string) int {
					r := pagesRequest(t, "PUT", "/api/v1/pages/theirs/data/cron", ws, user, role, pagesWebhookPayload)
					r.SetPathValue("slug", "theirs")
					r.SetPathValue("panelId", "cron")
					w := httptest.NewRecorder()
					h.PushData(w, r)
					return w.Code
				}
				if got := push("manager", role); got != tc.push {
					t.Errorf("push: %d, want %d", got, tc.push)
				}
				if w := pagesWebhookCreateRaw(t, h, ws, "manager", role, "theirs", `{"panel":"jiny","name":"new"}`); w.Code != tc.issued {
					t.Errorf("new webhook: %d, want %d: %s", w.Code, tc.issued, w.Body)
				}
				token, digest, err := mintPageWebhookToken()
				if err != nil {
					t.Fatal(err)
				}
				mustExec(t, h.db, `INSERT INTO page_webhooks(id,panel_id,token_hash,created_by_user_id,created_at) SELECT 'old',pp.id,?,'manager',? FROM page_panels pp JOIN pages p ON p.id=pp.page_id WHERE p.slug='theirs' AND pp.panel_id='jiny'`, digest, tsformat.Format(time.Now()))
				if w := pagesWebhookFire(t, h, token, pagesWebhookPayload); w.Code >= 300 {
					t.Errorf("existing webhook: %s", fmt.Sprint(w.Code, w.Body))
				}
			})
		}
	}
}
