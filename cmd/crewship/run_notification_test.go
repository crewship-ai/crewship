package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// A channel outside Crewship gets the output of a run only when the run belongs
// to the whole workspace. The rest get the news and where to read it.
func TestRunNotificationPreview(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w'),('other','O','other')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','w','p','P','{}','h')`,
		`INSERT INTO users(id,email,full_name) VALUES('u','u@example.test','U')`,
		`INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('plan','w','Plan','p','0 1 * * *')`,
		`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,triggered_by_id,invoking_user_id,replay_of,started_at) VALUES
		 ('nightly','w','p','p','completed','run','schedule','plan',NULL,NULL,'2026-01-01T00:00:00Z'),
		 ('by-hand','w','p','p','completed','run','manual',NULL,'u',NULL,'2026-01-01T00:00:00Z'),
		 ('child','w','p','p','completed','run','call_pipeline','nightly',NULL,NULL,'2026-01-01T00:00:00Z'),
		 ('asked','w','p','p','completed','run','call_pipeline',NULL,NULL,NULL,'2026-01-01T00:00:00Z'),
		 ('asked-again','w','p','p','completed','run','manual',NULL,NULL,'asked','2026-01-01T00:00:00Z'),
		 ('blank','w','p','p','completed','run','',NULL,NULL,NULL,'2026-01-01T00:00:00Z'),
		 ('unknown','w','p','p','completed','run','imported',NULL,NULL,NULL,'2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, base := range []string{"", "https://crewship.example.com/"} {
		t.Setenv("CREWSHIP_PUBLIC_URL", base)
		for run, shared := range map[string]bool{"nightly": true, "by-hand": true, "child": true, "asked": false, "asked-again": false, "blank": false, "unknown": false, "gone": false} {
			got := runNotificationPreview(t.Context(), db.DB, logger, &pipeline.RunRecord{ID: run, WorkspaceID: "w", Output: "the answer"})
			if (got == "the answer") != shared || (!shared && !strings.Contains(got, "not included")) {
				t.Errorf("%s says %q", run, got)
			}
			if link := "https://crewship.example.com/activity?run=" + run; !shared && strings.Contains(got, link) != (base != "") {
				t.Errorf("%s with base %q links %q", run, base, got)
			}
		}
	}
	if got := runNotificationPreview(t.Context(), db.DB, logger, &pipeline.RunRecord{ID: "nightly", WorkspaceID: "other", Output: "the answer"}); got == "the answer" {
		t.Error("a run is shared outside its workspace")
	}
	if got := runNotificationPreview(t.Context(), db.DB, logger, &pipeline.RunRecord{ID: "asked", WorkspaceID: "w"}); got != "" {
		t.Errorf("a run without output says %q", got)
	}
}
