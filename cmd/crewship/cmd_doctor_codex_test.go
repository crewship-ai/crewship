package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDoctorCodexCrew(t *testing.T) {
	for state, want := range map[string]string{"": "WARN", "installed": "WARN", "offline_startup": "WARN", "unknown": "WARN", "shell_verified": "PASS", "blocked": "FAIL"} {
		t.Run(state, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/crews/crew" || r.URL.Query().Get("codex_readiness") != "1" {
					t.Errorf("path %s", r.URL)
				}
				if state == "" {
					fmt.Fprint(w, "{}")
					return
				}
				fmt.Fprintf(w, `{"codex_readiness":{"state":%q,"path":"nested","agent_id":"a"}}`, state)
			}))
			defer s.Close()
			got := checkCodexCrew(t.Context(), cli.NewClient(s.URL, "", "c012345678901234567890123"), "crew", "a")
			if state == "shell_verified" {
				for _, other := range []string{"", "b"} {
					if result := checkCodexCrew(t.Context(), cli.NewClient(s.URL, "", ""), "crew", other); result.status != "WARN" {
						t.Fatalf("unscoped PASS %+v", result)
					}
				}
			}
			if got.status != want {
				t.Fatalf("got %+v want %s", got, want)
			}
		})
	}
}
