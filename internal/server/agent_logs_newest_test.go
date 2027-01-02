package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/logcollector"
)

func TestAgentLogsReturnTheNewestUnlessAnOffsetIsGiven(t *testing.T) {
	s := newTestServerForT(t)
	dir := t.TempDir()
	w := logcollector.NewWriter(dir, s.logger)
	defer w.Close()
	for i := 1; i <= 300; i++ {
		if err := w.Append("crew-l", "agent-l", logcollector.LogEntry{Event: "text", Content: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	s.logReader = logcollector.NewReader(dir)
	for query, want := range map[string][2]string{
		"":                   {"201", "300"},
		"&limit=2":           {"299", "300"},
		"&offset=0&limit=2":  {"1", "2"},
		"&offset=10&limit=2": {"11", "12"},
	} {
		rec := httptest.NewRecorder()
		s.ipcMux.ServeHTTP(rec, httptest.NewRequest("GET", "/agents/agent-l/logs?crew_id=crew-l"+query, nil))
		var resp struct {
			Logs []logcollector.LogEntry `json:"logs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Logs) == 0 {
			t.Fatalf("%q: %d entries, %v", query, len(resp.Logs), err)
		}
		if got := [2]string{resp.Logs[0].Content, resp.Logs[len(resp.Logs)-1].Content}; got != want {
			t.Errorf("%q: lines %v, want %v", query, got, want)
		}
	}
}
