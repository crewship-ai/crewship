package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

const (
	hiddenByAccess  = "What it says comes from work you cannot open."
	hiddenUnproven  = "Crewship cannot verify access to the original work, so this message is hidden."
	originOfTheRun  = `json_extract(payload_json,'$.run_origin.run')`
	expiredRunStart = `2020-01-01T00:00:00.000000000Z`
)

// Retention deletes a run and leaves the messages it wrote. Whoever could read
// one still can, and nobody else: a run of the workspace stays open to it, the
// text of a chat follows the readers the chat has today, and a run that nobody
// can place stays hidden from owners too.
func TestInboxTextOutlivesItsRun(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	db := rig.h.db
	rig.addRun(t, "ra-manual", "manual", "", "")
	rig.addRun(t, "ra-called", "call_pipeline", "ra-manual", "")
	rig.addRun(t, "ra-called-private", "call_pipeline", rig.run, "")
	rig.addRun(t, "ra-replay", "manual", "", "ra-manual")
	rig.addRun(t, "ra-replay-private", "manual", "", rig.run)
	rig.addRun(t, "ra-unknown", "automation", "no-such-rule", "")
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('ra-guest','ra-guest@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m-guest',?,'ra-guest','MEMBER','restricted')`, rig.workspace)
	roles := map[string]string{"author": "MEMBER", "ra-participant": "MEMBER", "ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-member": "MEMBER", "ra-viewer": "VIEWER", "ra-guest": "MEMBER"}
	runs := map[string]string{rig.run: "private", "ra-manual": "shared", "ra-called": "shared", "ra-called-private": "private", "ra-replay": "shared", "ra-replay-private": "private", "ra-unknown": "unknown"}
	kinds := []string{"message", "run_needs_human"}
	for run := range runs {
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,body_md,sender_type,sender_name,state,payload_json) VALUES(?,?,'message',?,'MARK title','MARK body','pipeline','MARK name','unread',?)`,
			"message/"+run, rig.workspace, run+":tell", fmt.Sprintf(`{"subkind":"routine_update","pipeline_run_id":%q,"step_id":"tell"}`, run))
		// The key of a card names the first run that shared it, its context the last.
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,body_md,sender_type,sender_name,state,payload_json) VALUES(?,?,'run_needs_human',?,'MARK title','MARK body','pipeline','MARK name','unread',?)`,
			"run_needs_human/"+run, rig.workspace, "first-"+run, fmt.Sprintf(`{"context":{"run":%q}}`, run))
	}
	execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,body_md,sender_type,sender_name,state,payload_json) VALUES('told',?,'message','ra-manual:told','ra-guest','MARK title','MARK body','pipeline','MARK name','unread','{"subkind":"routine_update","pipeline_run_id":"ra-manual"}')`, rig.workspace)

	h := NewInboxHandler(readerDB(t, db), newTestLogger(), nil)
	read := func(t *testing.T, who, id string) (text bool, body, raw string) {
		t.Helper()
		user := who
		if who == "author" {
			user = rig.user
		}
		req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/inbox/x", nil), user, rig.workspace, roles[who])
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		h.Get(rec, req)
		var got struct {
			Title string `json:"title"`
			Body  string `json:"body_md"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatalf("%s reads %s: %d %s", who, id, rec.Code, rec.Body)
		}
		return got.Title == "MARK title" && got.Body == "MARK body", got.Body, rec.Body.String()
	}
	personal := map[string]bool{"author": true, "ra-participant": true}
	check := func(when string, inChat map[string]bool, hidden map[string]string) {
		t.Helper()
		// The readers only read, so they ask at the same time. The group ends
		// before the next change is made.
		t.Run(when, func(t *testing.T) {
			for who := range roles {
				t.Run(who, func(t *testing.T) {
					t.Parallel()
					for run, origin := range runs {
						for _, kind := range kinds {
							want := who != "ra-guest" && (origin == "shared" || origin == "private" && inChat[who])
							text, body, raw := read(t, who, kind+"/"+run)
							if text != want || !want && strings.Contains(strings.ReplaceAll(raw, `"id":"`+kind+"/"+run+`"`, ""), "MARK body") {
								t.Errorf("%s: %s reads the %s of the %s run %s: %v, want %v: %s", when, who, kind, origin, run, text, want, raw)
							}
							if !want && hidden != nil && body != hidden[origin] {
								t.Errorf("%s: %s is told %q about the %s of the %s run %s, want %q", when, who, body, kind, origin, run, hidden[origin])
							}
						}
					}
				})
			}
		})
		if text, _, raw := read(t, "ra-guest", "told"); !text {
			t.Errorf("%s: the guest a routine wrote to does not read it: %s", when, raw)
		}
	}
	check("before retention", personal, nil)

	execOrFatal(t, db, `UPDATE pipeline_runs SET status='completed', started_at='`+expiredRunStart+`'`)
	for range 4 { // a caller goes one sweep after the run it called
		if _, err := pipeline.SweepRunRetention(t.Context(), db, nil, rig.workspace, 90, 0); err != nil {
			t.Fatal(err)
		}
	}
	var left, unsaved int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM pipeline_runs),(SELECT COUNT(*) FROM inbox_items WHERE body_md='MARK body' AND `+originOfTheRun+` IS NULL)`).Scan(&left, &unsaved); err != nil || left != 0 {
		t.Fatalf("%d runs left, %v", left, err)
	}
	if unsaved != 0 {
		t.Errorf("%d items do not say where they came from", unsaved)
	}
	hidden := map[string]string{"shared": hiddenByAccess, "private": hiddenByAccess, "unknown": hiddenUnproven}
	check("after retention", personal, hidden)

	// Rights are those of today: who leaves the chat loses its text.
	execOrFatal(t, db, `DELETE FROM chat_participants WHERE chat_id=? AND user_id='ra-participant'`, rig.chat)
	check("after leaving the chat", map[string]bool{"author": true}, hidden)
	execOrFatal(t, db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id=?`, rig.user)
	asGuest := func(id string) {
		t.Helper()
		if text, _, raw := read(t, "author", id); text {
			t.Errorf("the author reads %s as a guest: %s", id, raw)
		}
	}
	asGuest("message/" + rig.run)
	asGuest("run_needs_human/" + rig.run)
	execOrFatal(t, db, `UPDATE workspace_members SET access_mode='trusted' WHERE user_id=?`, rig.user)
	// The chat is gone: nobody can be asked about any more.
	execOrFatal(t, db, `UPDATE inbox_items SET payload_json=json_set(payload_json,'$.run_origin.chat','gone-chat') WHERE json_extract(payload_json,'$.run_origin.chat') IS NOT NULL`)
	hidden["private"] = hiddenUnproven
	check("without the chat", nil, hidden)
}

// Only the origin of a run that is gone counts, and only for the text of that
// run. It never opens the text of a run that can still be asked.
func TestInboxOriginCannotStandInForAnotherRun(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	db := rig.h.db
	for id, payload := range map[string]string{
		"alive": fmt.Sprintf(`{"subkind":"routine_update","pipeline_run_id":%q,"run_origin":{"run":%q,"shared":true}}`, rig.run, rig.run),
		"other": `{"subkind":"routine_update","pipeline_run_id":"gone","run_origin":{"run":"another","shared":true}}`,
		"no-id": `{"subkind":"routine_update","pipeline_run_id":"gone","run_origin":{"shared":true}}`,
	} {
		run := "gone"
		if id == "alive" {
			run = rig.run
		}
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,body_md,sender_type,state,payload_json) VALUES(?,?,'message',?,'MARK title','MARK body','pipeline','unread',?)`, id, rig.workspace, run+":"+id, payload)
	}
	h := NewInboxHandler(db, newTestLogger(), nil)
	for who, role := range map[string]string{"ra-owner": "OWNER", "ra-member": "MEMBER"} {
		for _, id := range []string{"alive", "other", "no-id"} {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/inbox/x", nil), who, rig.workspace, role)
			req.SetPathValue("id", id)
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "MARK") {
				t.Errorf("%s reads %q: %d %s", who, id, rec.Code, rec.Body)
			}
		}
	}
}
