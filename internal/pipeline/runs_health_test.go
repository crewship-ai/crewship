package pipeline

import "testing"

// A success rate that counts half-done work, or a run that only asked a
// person, tells the owner that a routine works when it does not.
func TestHealthOutcomeCountsOnlyDoneWorkAsCompleted(t *testing.T) {
	for _, tc := range []struct{ status, outcome, want string }{
		{"completed", "", "completed"}, {"completed", "SUCCEEDED", "completed"}, {"completed", "NO_CHANGE", "completed"}, {"completed", "WORK_CREATED", "completed"},
		{"completed", "PARTIAL", "partial"}, {"completed", "NEEDS_HUMAN", "waiting"}, {"completed", "FAILED", "failed"},
		{"failed", "PARTIAL", "failed"}, {"cancelled", "PARTIAL", "stopped"}, {"running", "", "running"}, {"waiting", "", "waiting"},
	} {
		if got := healthOutcome(tc.status, tc.outcome); got != tc.want {
			t.Errorf("%s/%s = %s, want %s", tc.status, tc.outcome, got, tc.want)
		}
	}
}
