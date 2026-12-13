package api

import (
	"strings"
	"testing"
)

func TestValidateResumeDAG(t *testing.T) {
	cases := []struct {
		name  string
		tasks []resumeDAGTask
		want  string
	}{
		{"empty", nil, ""},
		{"chain", []resumeDAGTask{{"a", "[]"}, {"b", `["a"]`}, {"c", `["a","b"]`}}, ""},
		{"empty depends_on", []resumeDAGTask{{"a", ""}}, ""},
		{"missing task", []resumeDAGTask{{"a", `["gone"]`}}, "nonexistent"},
		{"bad json", []resumeDAGTask{{"a", `[`}}, "invalid depends_on"},
		{"cycle", []resumeDAGTask{{"a", `["b"]`}, {"b", `["a"]`}, {"c", "[]"}}, "circular dependency detected: 2 tasks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateResumeDAG(tc.tasks)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
