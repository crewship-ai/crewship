package pipeline

import (
	"context"
	"strings"
	"testing"
)

// Credentials v2 delivery gate on the routine vault resolver. An http step
// sends the value from the server to its target host (server-side use,
// Protected); a secret template in a code/script/notify step hands the value
// to routine code (the PIPELINE consumer), which needs an admin exception.
// SEALED and handle_only are always enforced; other refusals only with
// delivery_v2 (SetCredentialDeliveryV2).
func pipelineGateResolve(t *testing.T, set string, v2 bool, target string) (string, error) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	prev := credentialDeliveryV2.Load()
	SetCredentialDeliveryV2(v2)
	t.Cleanup(func() { SetCredentialDeliveryV2(prev) })
	db := openPolicyTestDB(t)
	t.Cleanup(func() { db.Close() })
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "tok-gate", "2026-01-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE credentials SET name = 'partner-key' WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	if set != "" {
		if _, err := db.Exec(`UPDATE credentials SET ` + set + ` WHERE id = 'c1'`); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if target != "" {
		ctx, _ = withCredentialTarget(ctx, target)
	}
	return NewVaultCredentialResolver(db)(ctx, RunScope{WorkspaceID: "ws_test"}, "API_KEY")
}

func assertPipelineRefused(t *testing.T, got string, err error) {
	t.Helper()
	if got != "" {
		t.Fatalf("value released: %q", got)
	}
	if err == nil || !strings.Contains(err.Error(), "partner-key") || strings.Contains(err.Error(), "tok-gate") {
		t.Fatalf("err = %v, want a refusal naming partner-key without the value", err)
	}
}

// http step: server-side use is Protected, even for SEALED with the flag on.
func TestPipelineDeliveryGate_HTTPStepSealedProtected(t *testing.T) {
	got, err := pipelineGateResolve(t, `sensitivity = 'SEALED'`, true, "api.partner.com")
	if err != nil || got != "tok-gate" {
		t.Fatalf("got (%q, %v), want the value for the server-side http step", got, err)
	}
}

// Secret template: SEALED never reaches routine code, flag off.
func TestPipelineDeliveryGate_TemplateSealedRefusedFlagOff(t *testing.T) {
	got, err := pipelineGateResolve(t, `sensitivity = 'SEALED', agent_delivery = 'exception'`, false, "")
	assertPipelineRefused(t, got, err)
}

// Secret template: handle_only never reaches routine code, flag off.
func TestPipelineDeliveryGate_TemplateHandleOnlyRefusedFlagOff(t *testing.T) {
	got, err := pipelineGateResolve(t, `handle_only = 1`, false, "")
	assertPipelineRefused(t, got, err)
}

// Secret template, plain secret: today's behaviour with the flag off,
// refused with it on.
func TestPipelineDeliveryGate_TemplatePlainFlagOffDeliveredFlagOnRefused(t *testing.T) {
	got, err := pipelineGateResolve(t, "", false, "")
	if err != nil || got != "tok-gate" {
		t.Fatalf("flag off: got (%q, %v), want the value for compatibility", got, err)
	}
	got, err = pipelineGateResolve(t, "", true, "")
	assertPipelineRefused(t, got, err)
}

// Secret template with an admin exception: delivered with the flag on.
func TestPipelineDeliveryGate_TemplateExceptionDeliveredFlagOn(t *testing.T) {
	got, err := pipelineGateResolve(t, `agent_delivery = 'exception'`, true, "")
	if err != nil || got != "tok-gate" {
		t.Fatalf("got (%q, %v), want the excepted value", got, err)
	}
}
