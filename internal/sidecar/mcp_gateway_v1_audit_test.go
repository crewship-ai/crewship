package sidecar

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- audit (G-04 / D8) --------------------------------------------------------

// Every call writes an intent record BEFORE the upstream sees the call and a
// result record after it. Both are attributed to the ACTING agent and run (not
// the agent that booted the sidecar), name server, tool and credential, and
// carry neither the arguments nor the secret.
func TestMCPGatewayV1_AuditIntentBeforeCallResultAfter(t *testing.T) {
	h := newGatewayHarness(t)
	// Hold delivery back so the spool still holds the intent when the
	// upstream runs (a delivered, acknowledged spool is compacted to empty).
	h.authority.auditFail.Store(true)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	intentSpooled := make(chan bool, 1)
	up.mu.Lock()
	up.onCall = func(string) {
		// The intent must already be durable when the upstream runs.
		b, _ := os.ReadFile(h.s.mcpV1.audit.spoolPath)
		intentSpooled <- strings.Contains(string(b), `"phase":"intent"`)
	}
	up.mu.Unlock()
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "argument-must-not-be-audited"}); isErr {
		t.Fatal(text)
	}
	if !<-intentSpooled {
		t.Fatal("upstream ran before the intent record was spooled")
	}
	h.authority.auditFail.Store(false)
	recs := h.authority.waitAudit(t, 2)
	intent, result := recs[0], recs[1]
	if intent.Phase != "intent" || result.Phase != "result" {
		t.Fatalf("phases = %q,%q, want intent,result", intent.Phase, result.Phase)
	}
	if intent.EventID == "" || intent.EventID != result.EventID {
		t.Fatalf("intent and result must share one event id: %q vs %q", intent.EventID, result.EventID)
	}
	for _, r := range recs {
		if r.AgentID != "agent-a" || r.RunID != "run-1" || r.ServerID != "srv-1" || r.ToolName != "echo" ||
			r.CredentialID != "cred-srv-1" || r.WorkspaceID != gwWorkspace || r.CrewID != gwCrew {
			t.Fatalf("audit record misattributed: %+v", r)
		}
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), "argument-must-not-be-audited") || strings.Contains(string(raw), gwSecret) {
			t.Fatalf("audit record carries arguments or the secret: %s", raw)
		}
	}
	if result.Status != "success" {
		t.Fatalf("result status %q, want success", result.Status)
	}
}

// A refused call (disabled tool) is audited as denied, without an upstream call.
func TestMCPGatewayV1_AuditRecordsDenial(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	callText(t, cs, "forbidden", nil)
	recs := h.authority.waitAudit(t, 1)
	if recs[0].Status != "denied" || recs[0].ToolName != "forbidden" || recs[0].AgentID != "agent-a" {
		t.Fatalf("denial audit = %+v", recs[0])
	}
}

// When the in-memory queue is full (crewshipd not accepting) and no room
// appears within the wait budget, the next call is refused before egress.
func TestMCPGatewayV1_AuditQueueFullRefusesCall(t *testing.T) {
	h := newGatewayHarness(t)
	h.authority.auditFail.Store(true)
	h.s.mcpV1.audit.maxPending = 2 // one call = intent + result
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "1"}); isErr {
		t.Fatal(text)
	}
	start := time.Now()
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "2"})
	if !isErr || !strings.Contains(text, "audit") {
		t.Fatalf("full audit queue: %q (isError=%v), want refusal", text, isErr)
	}
	if waited := time.Since(start); waited < mcpAuditEnqueueWait {
		t.Fatalf("refused after %v, want a wait of at least %v for room", waited, mcpAuditEnqueueWait)
	}
	if up.calls("echo") != 1 {
		t.Fatalf("call reached the upstream with the audit queue full (echo calls %d)", up.calls("echo"))
	}
}

// When the spool cannot be written the call is refused before egress.
func TestMCPGatewayV1_AuditSpoolUnavailableRefusesCall(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newGatewayHarness(t)
	// Point the state dir at a regular file: the spool cannot be created.
	t.Setenv(runStateDirEnv, blocker)
	h.s.mcpV1.audit.Close()
	h.s.mcpV1.audit = newMCPAuditor(h.s.ipc, h.s.logger)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "audit") {
		t.Fatalf("unwritable spool: %q (isError=%v), want refusal", text, isErr)
	}
	if up.calls("echo") != 0 {
		t.Fatal("call reached the upstream without a durable intent")
	}
}

// crewshipd being down loses nothing: records stay in the spool, survive a
// sidecar restart, and are delivered exactly once when it recovers.
func TestMCPGatewayV1_AuditSpoolSurvivesRestartAndDeliversOnce(t *testing.T) {
	h := newGatewayHarness(t)
	h.authority.auditFail.Store(true)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	for i := 0; i < 3; i++ {
		if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
			t.Fatal(text)
		}
	}
	// Wait until delivery was attempted and failed at least once.
	deadline := time.Now().Add(3 * time.Second)
	for h.authority.auditCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// "Restart": a new auditor on the same state dir.
	h.s.mcpV1.audit.Close()
	// crewshipd stays down across the restart, so the replay count cannot
	// race with a delivery by the new worker.
	restarted := newMCPAuditor(h.s.ipc, h.s.logger)
	restarted.retryBase.Store(int64(20 * time.Millisecond))
	t.Cleanup(restarted.Close)
	if got := restarted.Pending(); got != 6 {
		t.Fatalf("records replayed from spool = %d, want 6 (3 intents + 3 results)", got)
	}
	h.authority.auditFail.Store(false)
	h.authority.waitAudit(t, 6)
	time.Sleep(100 * time.Millisecond) // any duplicate delivery would land now
	recs := h.authority.auditRecords()
	seen := map[string]bool{}
	for _, r := range recs {
		key := r.EventID + "/" + r.Phase
		if seen[key] {
			t.Fatalf("record %s delivered twice", key)
		}
		seen[key] = true
	}
	if len(seen) != 6 {
		t.Fatalf("delivered %d distinct records, want 6", len(seen))
	}
	deadline = time.Now().Add(3 * time.Second)
	for restarted.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if restarted.Pending() != 0 {
		t.Fatalf("pending after delivery = %d, want 0", restarted.Pending())
	}
	// Compacted: a third start replays nothing.
	third := newMCPAuditor(h.s.ipc, h.s.logger)
	defer third.Close()
	if third.Pending() != 0 {
		t.Fatalf("delivered records replayed again after restart: %d", third.Pending())
	}
}

// The spool lives in the sidecar's private state dir with owner-only access.
func TestMCPGatewayV1_AuditSpoolIsPrivate(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	callText(t, cs, "echo", map[string]any{"msg": "x"})
	st, err := os.Stat(h.s.mcpV1.audit.spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("spool mode %v, want 0600", st.Mode().Perm())
	}
	if !strings.HasPrefix(h.s.mcpV1.audit.spoolPath, h.stateDir) {
		t.Fatalf("spool %q outside the state dir %q", h.s.mcpV1.audit.spoolPath, h.stateDir)
	}
}

// A permanently rejected record (4xx) is dropped from the queue after one
// attempt instead of blocking every later record forever.
func TestMCPAuditor_PermanentRejectionDoesNotWedgeQueue(t *testing.T) {
	h := newGatewayHarness(t)
	a := h.s.mcpV1.audit
	if err := a.Intent(mcpAuditRecord{EventID: "poison", Phase: "intent"}); err != nil {
		t.Fatalf("enqueue poison: %v", err)
	}
	if err := a.Intent(mcpAuditRecord{EventID: "good", Phase: "intent"}); err != nil {
		t.Fatalf("enqueue good: %v", err)
	}
	recs := h.authority.waitAudit(t, 1)
	if recs[0].EventID != "good" {
		t.Fatalf("delivered %q, want the record behind the poison one", recs[0].EventID)
	}
	deadline := time.Now().Add(3 * time.Second)
	for a.Pending() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.Pending() != 0 {
		t.Fatalf("queue wedged: %d pending", a.Pending())
	}
}
