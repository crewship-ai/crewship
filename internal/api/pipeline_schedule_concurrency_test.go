package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type scheduleBodyRead func([]byte) (int, error)

func (read scheduleBodyRead) Read(p []byte) (int, error) { return read(p) }

func TestScheduleConcurrentRenameAndCron(t *testing.T) {
	const rename = `{"name":"renamed"}`
	const timing = `{"cron_expr":"0 12 * * *","timezone":"Europe/Prague"}`
	for _, tc := range []struct{ name, first, second string }{
		{"rename_waits", rename, timing}, {"cron_waits", timing, rename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, user, ws := scheduleHandlerRig(t)
			seedPipelineRow(t, db, ws, "pln_concurrent", "concurrent")
			s, err := h.schedules.Save(t.Context(), pipeline.SaveScheduleInput{
				WorkspaceID: ws, Name: "original", TargetPipelineID: "pln_concurrent", CronExpr: "0 9 * * *", Timezone: "UTC", Enabled: true, CatchupPolicy: "skip", CreatorKind: pipeline.ScheduleCreatorAgent,
			})
			if err != nil {
				t.Fatal(err)
			}
			get := func() *pipeline.Schedule {
				t.Helper()
				got, err := h.schedules.GetByID(t.Context(), s.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			patch := func(body io.Reader, want int) {
				t.Helper()
				r := asPerson(httptest.NewRequest(http.MethodPatch, "/schedule", body), user, ws, "OWNER")
				r.SetPathValue("scheduleId", s.ID)
				rr := httptest.NewRecorder()
				h.UpdateSchedule(rr, r)
				if rr.Code != want {
					t.Errorf("PATCH status %d, want %d: %s", rr.Code, want, rr.Body)
				}
			}
			// The handler loads the schedule before reading the body. Commit a
			// competing PATCH at that boundary, without sleeps or goroutines.
			var committed *pipeline.Schedule
			body := strings.NewReader(tc.first)
			patch(scheduleBodyRead(func(p []byte) (int, error) {
				if committed == nil {
					patch(strings.NewReader(tc.second), http.StatusOK)
					committed = get()
				}
				return body.Read(p)
			}), http.StatusConflict)
			if committed == nil {
				t.Fatal("PATCH body was never read")
			}
			if got := get(); !reflect.DeepEqual(got, committed) {
				t.Errorf("stale PATCH changed committed schedule from %q %q %q editor=%q to %q %q %q editor=%q", committed.Name, committed.CronExpr, committed.Timezone, committed.CreatorUserID, got.Name, got.CronExpr, got.Timezone, got.CreatorUserID)
			}
			checkEditor := func(want string) {
				t.Helper()
				var editor string
				if err := db.QueryRow("SELECT COALESCE(editor_user_id,'') FROM trigger_authors WHERE kind='routine_schedule' AND trigger_id=?", s.ID).Scan(&editor); err != nil {
					t.Fatal(err)
				}
				if editor != want {
					t.Errorf("trigger editor = %q, want %q", editor, want)
				}
			}
			checkEditor(committed.CreatorUserID)
			// A fresh retry merges both edits and preserves unrelated fields.
			patch(strings.NewReader(tc.first), http.StatusOK)
			checkEditor(user)
			got := get()
			if got.Name != "renamed" || got.CronExpr != "0 12 * * *" || got.Timezone != "Europe/Prague" || got.CreatorUserID != user || got.CreatorKind != pipeline.ScheduleCreatorHuman || got.CatchupPolicy != "skip" || !got.Enabled {
				t.Errorf("retry: name=%q cron=%q timezone=%q editor=%q kind=%q catchup=%q enabled=%v", got.Name, got.CronExpr, got.Timezone, got.CreatorUserID, got.CreatorKind, got.CatchupPolicy, got.Enabled)
			}
		})
	}
}
