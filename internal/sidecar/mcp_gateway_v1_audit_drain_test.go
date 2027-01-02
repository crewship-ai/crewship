package sidecar

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mcpauditspool"
)

// D8: crewshipd reads this spool out of the crew container before stopping it
// (internal/provider/docker drainGatewayAudit) and parses it with
// mcpauditspool. The writer and that reader must agree on the path and on
// which records are still owed.
func TestMCPAuditSpool_ReaderSeesExactlyTheUndeliveredRecords(t *testing.T) {
	h := newGatewayHarness(t)
	a := h.s.mcpV1.audit
	if want := mcpauditspool.Path(h.stateDir, gwCrew); a.spoolPath != want {
		t.Fatalf("sidecar spool %q, drain reads %q", a.spoolPath, want)
	}
	if filepath.Base(a.spoolPath) != mcpauditspool.FileName(gwCrew) {
		t.Fatalf("spool file %q, drain names %q", filepath.Base(a.spoolPath), mcpauditspool.FileName(gwCrew))
	}
	// One record delivered and acknowledged while crewshipd is reachable ...
	if err := a.Intent(mcpAuditRecord{EventID: "delivered", Phase: "intent", AgentID: "agent-a"}); err != nil {
		t.Fatal(err)
	}
	h.authority.waitAudit(t, 1)
	// ... then crewshipd stops accepting, and two more stay pending.
	h.authority.auditFail.Store(true)
	if err := a.Intent(mcpAuditRecord{EventID: "owed", Phase: "intent", AgentID: "agent-a"}); err != nil {
		t.Fatal(err)
	}
	a.Record(mcpAuditRecord{EventID: "owed", Phase: "result", Status: "success", AgentID: "agent-a"})
	deadline := time.Now().Add(3 * time.Second)
	for h.authority.auditCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(a.spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	pending := mcpauditspool.Pending(raw)
	var got []string
	for _, p := range pending {
		var r mcpAuditRecord
		if err := json.Unmarshal(p, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, r.key())
	}
	if len(got) != 2 || got[0] != "owed/intent" || got[1] != "owed/result" {
		t.Fatalf("reader sees %v, want [owed/intent owed/result]", got)
	}
}
