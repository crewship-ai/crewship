package pipeline

import "testing"

// A replay that waited and was resumed names what it replays only in its row.
func TestReplayOriginSurvivesAResume(t *testing.T) {
	db := openResumeTestDB(t)
	exec := NewExecutor(NewStore(db), NewResolver(db), newMockRunner(), nil)
	for _, r := range []struct{ id, via, of string }{
		{"hook", "webhook", ""}, {"hook-1", "manual", "hook"}, {"hook-2", "manual", "hook-1"},
		{"hand", "manual", ""}, {"hand-1", "manual", "hand"},
		{"orphan", "manual", "deleted"}, {"orphan-1", "manual", "orphan"},
		{"loop-a", "manual", "loop-b"}, {"loop-b", "manual", "loop-a"},
	} {
		if _, err := db.Exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,triggered_via,replay_of) VALUES(?,'ws_test','p','p','waiting','run','2026-12-24T00:00:00Z',?,NULLIF(?,''))`, r.id, r.via, r.of); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		in   RunInput
		want bool
	}{
		{"replay", RunInput{ReplayOf: "hook"}, true},
		{"resumed replay", RunInput{resume: true, RunIDOverride: "hook-2"}, true},
		{"resumed replay of a manual run", RunInput{resume: true, RunIDOverride: "hand-1"}, false},
		{"replay of a manual run", RunInput{ReplayOf: "hand-1"}, false},
		{"rows that name each other", RunInput{ReplayOf: "loop-a"}, false},
		{"replay of a deleted run", RunInput{ReplayOf: "deleted"}, true},
		{"replay of a run whose source was deleted", RunInput{ReplayOf: "orphan-1"}, true},
		{"new run", RunInput{RunIDOverride: "hook-2"}, false},
	} {
		tc.in.WorkspaceID = "ws_test"
		if got, err := exec.replaysWebhook(t.Context(), tc.in); err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
