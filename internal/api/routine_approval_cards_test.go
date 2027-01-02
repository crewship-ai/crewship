package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// The workspace's card is for ADMIN and OWNER, a schedule's card for MANAGER
// too, and neither is seen from another workspace.
func TestApprovalCardsReachWhoCanAct(t *testing.T) {
	r := newVersionRig(t)
	mustExec(t, r.h.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws_else','Else','else')`)
	mustExec(t, r.h.db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,target_pipeline_version,cron_expr,timezone,enabled,next_run_at) VALUES('sch_card',?,'Nightly',?,1,'0 8 * * *','UTC',1,?)`,
		r.ws, r.rID, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
	s := pipeline.NewPipelineScheduler(pipeline.NewScheduleStore(r.h.db), r.h.store, r.h.newExecutor(), testLogger())
	s.Start(t.Context())
	defer s.Stop()
	waitFor(t, "schedule card", func() bool {
		var n int
		return r.h.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE source_id='routine_approval:schedule:sch_card'`).Scan(&n) == nil && n == 1
	})
	if err := pipeline.SyncApprovalCards(t.Context(), r.h.db, testLogger()); err != nil {
		t.Fatal(err)
	}
	inbox := NewInboxHandler(r.h.db, testLogger(), nil)
	for _, c := range []struct{ ws, role, want string }{
		{r.ws, "OWNER", "schedule:sch_card workspace"},
		{r.ws, "ADMIN", "schedule:sch_card workspace"},
		{r.ws, "MANAGER", "schedule:sch_card"},
		{r.ws, "MEMBER", ""},
		{"ws_else", "OWNER", ""},
	} {
		rr := httptest.NewRecorder()
		inbox.List(rr, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), r.owner, c.ws, c.role))
		var page struct {
			Rows []struct {
				SourceID string `json:"source_id"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil || rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %v %.200s", c.role, rr.Code, err, rr.Body)
		}
		var got []string
		for _, item := range page.Rows {
			if card, ok := strings.CutPrefix(item.SourceID, "routine_approval:"); ok {
				got = append(got, card)
			}
		}
		sort.Strings(got)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s in %s sees %q, want %q", c.role, c.ws, got, c.want)
		}
	}
}
