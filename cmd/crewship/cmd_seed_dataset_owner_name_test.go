package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDatasetOwnerNameReplacesOnlyThePlaceholder(t *testing.T) {
	for _, tc := range []struct {
		current, want string
		patched       bool
	}{
		{"Demo", "CREATED", true},
		{"Demo Owner", "CREATED", true},
		{"", "CREATED", true},
		{"Jana Svobodová", "EXISTING", false},
	} {
		patched := ""
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "ws", "slug": "ws", "name": "Harbor Goods"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/ws/members":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"user_id": "demo", "role": "OWNER", "user": map[string]string{"id": "demo", "email": "demo@crewship.ai", "full_name": tc.current}}})
			case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/users/me":
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				patched = body["full_name"]
				w.Write([]byte(`{}`))
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		r, err := datasetOwnerName(cli.NewClient(srv.URL, "admin", "ws"), cli.NewClient(srv.URL, "demo", "ws"), "demo@crewship.ai")
		srv.Close()
		if err != nil || r.Status != tc.want || (patched == seeddata.DemoOwnerName) != tc.patched || (!tc.patched && patched != "") {
			t.Errorf("%q: %+v %v patched=%q", tc.current, r, err, patched)
		}
	}
}
