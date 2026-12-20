//go:build !clionly

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// An older server can still report a block; the CLI shows its reason.
const oldServerReason = "Crewship 1.0 does not support Codex with tools on the default Docker server (UID 1001)."

func TestDoctorCodexCrew(t *testing.T) {
	for state, want := range map[string]string{"": "WARN", "installed": "WARN", "offline_startup": "WARN", "unknown": "WARN", "shell_verified": "WARN", "blocked": "FAIL", "supported": "OK"} {
		t.Run(state, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/crews/crew" || r.URL.Query().Get("codex_readiness") != "1" {
					t.Errorf("path %s", r.URL)
				}
				if state == "" {
					fmt.Fprint(w, "{}")
					return
				}
				fmt.Fprintf(w, `{"codex_readiness":{"state":%q,"reasons":[%q]}}`, state, oldServerReason)
			}))
			defer s.Close()
			got := checkCodexCrew(t.Context(), cli.NewClient(s.URL, "", "c012345678901234567890123"), "crew")
			if state == "blocked" && !strings.Contains(got.detail, oldServerReason) {
				t.Fatal(got)
			}
			if got.status != want {
				t.Fatalf("got %+v want %s", got, want)
			}
		})
	}
}
