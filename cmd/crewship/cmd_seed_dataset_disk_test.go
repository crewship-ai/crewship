package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDatasetCheckDiskStopsBeforeChangesOnAFullServer(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
		fail       bool
	}{
		{"full", `{"disk":{"free_bytes":0,"total_bytes":100}}`, 200, "PREREQ", true},
		{"low", fmt.Sprintf(`{"disk":{"free_bytes":%d,"total_bytes":%d}}`, 4<<30, 100<<30), 200, "PREREQ", true},
		{"room", fmt.Sprintf(`{"disk":{"free_bytes":%d,"total_bytes":%d}}`, 56<<30, 100<<30), 200, "EXISTING", false},
		{"hidden", `{"error":"forbidden"}`, 403, "SKIP", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/health" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			r, err := datasetCheckDisk(cli.NewClient(srv.URL, "owner", ""))
			if r.Status != tc.want || (err != nil) != tc.fail {
				t.Fatalf("%+v %v", r, err)
			}
			if tc.fail && !strings.Contains(err.Error(), "5 GB") {
				t.Fatalf("message: %v", err)
			}
		})
	}
}
