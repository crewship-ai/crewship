package main

import "testing"

func TestVerifyBoardReviewMatchesTheSeedCriterion(t *testing.T) {
	for _, tc := range []struct {
		status string
		flag   bool
		want   bool
	}{
		{"AWAITING_APPROVAL", false, true},
		{"AWAITING_APPROVAL", true, true},
		{"IN_PROGRESS", true, true},
		{"PENDING", false, false},
		{"COMPLETED", true, false},
		{"SKIPPED", true, false},
	} {
		if got := verifyBoardReviewVisible(verifyObject{"status": tc.status, "needs_review": tc.flag}); got != tc.want {
			t.Errorf("%s needs_review=%v: %v", tc.status, tc.flag, got)
		}
	}
}
