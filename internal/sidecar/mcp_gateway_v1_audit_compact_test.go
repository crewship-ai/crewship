package sidecar

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mcpauditspool"
)

// newCompactTestAuditor starts an auditor on a private state dir whose
// crewshipd accepts every record except the one with event id "tail".
func newCompactTestAuditor(t *testing.T) (*mcpAuditor, *atomic.Int64) {
	t.Helper()
	t.Setenv(runStateDirEnv, t.TempDir())
	var accepted atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rec mcpAuditRecord
		body, _ := io.ReadAll(r.Body)
		if json.Unmarshal(body, &rec) != nil || rec.EventID == "tail" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		accepted.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	a := newMCPAuditor(&IPCConfig{BaseURL: srv.URL, Token: "t", CrewID: "crew-c"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(a.Close)
	a.mu.Lock()
	a.retryBase = 10 * time.Millisecond
	a.mu.Unlock()
	return a, &accepted
}

func compactTestRecord(id string) mcpAuditRecord {
	return mcpAuditRecord{EventID: id, Phase: "intent", WorkspaceID: "ws", CrewID: "crew-c", AgentID: "agent-a",
		RunID: "run-1", ServerID: "srv-1", ToolName: "echo"}
}

// Review 2 finding 6: the spool only shrank when the queue emptied, so a queue
// that never empties grew it by every delivered record plus its ack, past what
// the drain reads. Here the last record never gets through, the queue never
// empties, and the spool must still be compacted down to what is owed.
func TestMCPAuditor_SpoolCompactsWhileQueueNeverEmpties(t *testing.T) {
	a, accepted := newCompactTestAuditor(t)
	a.mu.Lock()
	a.compactMinBytes = 4 << 10
	a.mu.Unlock()

	const delivered = 300
	for i := range delivered {
		a.Record(compactTestRecord(fmt.Sprintf("ok-%d", i)))
	}
	a.Record(compactTestRecord("tail"))
	deadline := time.Now().Add(10 * time.Second)
	for (accepted.Load() < delivered || a.Pending() != 1) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.Pending() != 1 {
		t.Fatalf("pending = %d, want only the tail", a.Pending())
	}
	raw, err := os.ReadFile(a.spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	// 300 records and acks are ~90 KiB uncompacted; compaction keeps the
	// file within twice the larger of the threshold and the owed bytes.
	if len(raw) > 16<<10 {
		t.Fatalf("spool is %d bytes with one record owed; it was never compacted", len(raw))
	}
	pending := mcpauditspool.Pending(raw)
	if len(pending) != 1 {
		t.Fatalf("drain would read %d owed records, want 1", len(pending))
	}
	var rec mcpAuditRecord
	if err := json.Unmarshal(pending[0], &rec); err != nil || rec.EventID != "tail" {
		t.Fatalf("owed record = %s, want the tail", pending[0])
	}
	if _, err := os.Stat(a.spoolPath + ".compact"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("compaction left its temporary file behind: %v", err)
	}
	// The compacted spool is still the one the auditor appends to.
	a.Record(compactTestRecord("tail2"))
	raw, _ = os.ReadFile(a.spoolPath)
	if got := len(mcpauditspool.Pending(raw)); got != 2 {
		t.Fatalf("after compaction the spool holds %d owed records, want 2", got)
	}
}

// Intent waits on the spool bytes of the pending records as well as their
// count, so the spool stays below the drain limit whatever the record size.
func TestMCPAuditor_IntentRefusedPastLiveByteBound(t *testing.T) {
	a, _ := newCompactTestAuditor(t)
	a.mu.Lock()
	a.maxLiveBytes = 2 << 10
	a.mu.Unlock()
	// The head never gets through, so nothing is ever acknowledged.
	if err := a.Intent(compactTestRecord("tail")); err != nil {
		t.Fatal(err)
	}
	admitted := 1
	for i := range 100 {
		if err := a.Intent(compactTestRecord(fmt.Sprintf("more-%d", i))); err != nil {
			if !errors.Is(err, errMCPAuditFull) {
				t.Fatalf("Intent: %v, want %v", err, errMCPAuditFull)
			}
			break
		}
		admitted++
	}
	if admitted >= 100 {
		t.Fatalf("admitted %d intents past a %d-byte bound", admitted, 2<<10)
	}
	if mcpAuditMaxLiveBytes*4 >= mcpauditspool.MaxSpoolBytes {
		t.Fatalf("live bound %d lets the spool reach the drain limit %d", mcpAuditMaxLiveBytes, mcpauditspool.MaxSpoolBytes)
	}
}
