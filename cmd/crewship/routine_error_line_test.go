package main

import "testing"

func TestRunErrorLine(t *testing.T) {
	for _, tc := range []struct{ status, message, want string }{
		{"COMPLETED", "no outcome reported", "Outcome: the agent did not report one"},
		{"completed", "no outcome reported", "Outcome: the agent did not report one"},
		{"FAILED", "no outcome reported", "Error: no outcome reported"},
		{"COMPLETED", "disk full", "Error: disk full"},
	} {
		if got := runErrorLine(tc.status, tc.message); got != tc.want {
			t.Errorf("runErrorLine(%q, %q) = %q, want %q", tc.status, tc.message, got, tc.want)
		}
	}
}
