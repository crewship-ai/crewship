package api

import (
	"strings"
	"testing"
)

// #5420: a refused workspace chain is pending until an OWNER reseals it, and
// the incident names the command.
func TestAuditResealPending(t *testing.T) {
	r := &Router{auditAlerts: &auditChainAlerter{}}
	if r.AuditResealPending() != 0 {
		t.Fatal("pending before any refusal")
	}
	r.auditAlerts.markResealPending("ws_a", true)
	r.auditAlerts.markResealPending("ws_a", true)
	r.auditAlerts.markResealPending("ws_b", true)
	if got := r.AuditResealPending(); got != 2 {
		t.Fatalf("pending = %d, want 2", got)
	}
	r.auditAlerts.markResealPending("ws_a", false)
	if got := r.AuditResealPending(); got != 1 {
		t.Fatalf("pending after reseal = %d, want 1", got)
	}
	if (*Router)(nil).AuditResealPending() != 0 || (&Router{}).AuditResealPending() != 0 {
		t.Fatal("router without an alerter reports pending")
	}
	if !strings.Contains(auditResealHint, "crewship audit reseal --scope workspace") || !strings.Contains(auditResealHint, "crewship audit head") {
		t.Fatal("hint does not name the commands")
	}
}
