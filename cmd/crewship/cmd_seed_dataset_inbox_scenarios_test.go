package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetInboxScenarios(t *testing.T) {
	for _, absent := range []bool{false, true} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if absent {
				http.NotFound(w, r)
				return
			}
			var input struct {
				Key     string
				Version int
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Version != 1 {
				http.Error(w, "bad request", 400)
				return
			}
			status, id := "CREATED", "id-1"
			switch input.Key {
			case "custom":
				status = "EXISTING"
			case "digest":
				id = "bad\nID"
			case "paused_schedule":
				status = "MISSING"
				id = ""
			}
			json.NewEncoder(w).Encode(map[string]string{"key": input.Key, "status": status, "id": id})
		}))
		var out bytes.Buffer
		rows, err := seedDatasetInboxScenarios(t.Context(), cli.NewClient(s.URL, "test", covWorkspaceIDCli1), &out)
		s.Close()
		if len(rows) != 21 || err == nil {
			t.Fatalf("got %d rows, err %v", len(rows), err)
		}
		expected, count := []string{"EXISTING custom id-1", "CREATED run_needs_input id-1", "FAILED digest", "PLANNED dm"}, 4
		if absent {
			expected = []string{"MISSING digest", "PLANNED dm"}
			count = 17
		}
		for _, line := range expected {
			if !strings.Contains(out.String(), line+"\n") {
				t.Fatalf("missing %q in %s", line, out.String())
			}
		}
		if strings.Contains(out.String(), "bad\nID") || !strings.HasPrefix(err.Error(), fmt.Sprint(count)+" ") {
			t.Fatalf("unexpected output %s or error %v", out.String(), err)
		}
	}
}
