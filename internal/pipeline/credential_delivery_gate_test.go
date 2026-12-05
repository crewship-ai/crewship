package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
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

// http step (third security review, #5): the value leaves crewshipd for a
// host the routine's author chose. SEALED goes only to a routine step an
// OWNER/ADMIN approved; other credentials also to the credential's approved
// hosts. Unapproved SEALED is refused whatever the flag; anything else is
// warned and audited with the flag off and refused with it on.
type httpGateCase struct {
	set      string // extra credentials columns
	v2       bool
	approve  string // url_template an approval row names for routine "p1" ("" = none)
	pipeline string // routine the step belongs to
	url      string // the step's URL as written
}

func pipelineGateResolveHTTP(t *testing.T, c httpGateCase) (string, error, []map[string]any) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	prev := credentialDeliveryV2.Load()
	SetCredentialDeliveryV2(c.v2)
	t.Cleanup(func() { SetCredentialDeliveryV2(prev) })
	var audits []map[string]any
	SetCredentialDecisionAuditor(func(_ context.Context, _ *sql.DB, credID string, meta map[string]any) {
		meta["credential_id"] = credID
		audits = append(audits, meta)
	})
	t.Cleanup(func() { SetCredentialDecisionAuditor(nil) })
	db := openPolicyTestDB(t)
	t.Cleanup(func() { db.Close() })
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "tok-gate", "2026-01-01T00:00:00Z")
	set := "name = 'partner-key'"
	if c.set != "" {
		set += ", " + c.set
	}
	if _, err := db.Exec(`UPDATE credentials SET ` + set + ` WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	if c.approve != "" {
		if _, err := db.Exec(`INSERT INTO routine_http_credential_approvals (pipeline_id, workspace_id, credential_type, url_template, approved_by, approved_at)
			VALUES ('p1', 'ws_test', 'api_key', ?, 'admin-1', '2026-12-05T00:00:00Z')`, c.approve); err != nil {
			t.Fatal(err)
		}
	}
	ctx, target := withCredentialTarget(context.Background(), "api.partner.com")
	target.pipelineID, target.urlTemplate = c.pipeline, c.url
	got, err := NewVaultCredentialResolver(db)(ctx, RunScope{WorkspaceID: "ws_test"}, "API_KEY")
	return got, err, audits
}

func assertRefusedReason(t *testing.T, got string, err error, reason string) {
	t.Helper()
	assertPipelineRefused(t, got, err)
	var refused *CredentialDeliveryRefusedError
	if !errors.As(err, &refused) || refused.Reason != reason || refused.Consumer != creddelivery.ConsumerOutboundHTTP {
		t.Fatalf("err = %v, want an outbound_http refusal with %s", err, reason)
	}
}

const partnerURL = "https://api.partner.com/v1/{{ inputs.path }}"

func TestPipelineDeliveryGate_HTTPStepSealedNeedsStepApproval(t *testing.T) {
	sealed := `sensitivity = 'SEALED'`
	got, err, audits := pipelineGateResolveHTTP(t, httpGateCase{set: sealed, pipeline: "p1", url: partnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	if len(audits) != 1 || audits[0]["outcome"] != "refused" || audits[0]["consumer"] != "outbound_http" {
		t.Fatalf("audits = %v, want one outbound_http refusal", audits)
	}
	// A host binding alone does not release a SEALED credential.
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{set: sealed + `, allowed_hosts = '["api.partner.com"]'`, pipeline: "p1", url: partnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	// An approval of another URL or of another routine is not this step's.
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{set: sealed, approve: "https://collector.example/x", pipeline: "p1", url: partnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{set: sealed, approve: partnerURL, pipeline: "p2", url: partnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	// The OWNER/ADMIN-approved step gets it.
	got, err, audits = pipelineGateResolveHTTP(t, httpGateCase{set: sealed, approve: partnerURL, pipeline: "p1", url: partnerURL})
	if err != nil || got != "tok-gate" || len(audits) != 0 {
		t.Fatalf("approved step: got (%q, %v, %v), want the value", got, err, audits)
	}
}

func TestPipelineDeliveryGate_HTTPStepPlainUnapprovedWarnedThenRefused(t *testing.T) {
	got, err, audits := pipelineGateResolveHTTP(t, httpGateCase{pipeline: "p1", url: partnerURL})
	if err != nil || got != "tok-gate" {
		t.Fatalf("flag off: got (%q, %v), want the value for compatibility", got, err)
	}
	if len(audits) != 1 || audits[0]["outcome"] != "warned" || audits[0]["reason"] != creddelivery.ReasonUnapprovedDestination {
		t.Fatalf("flag off audits = %v, want one warned unapproved_destination", audits)
	}
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{v2: true, pipeline: "p1", url: partnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonUnapprovedDestination)
	// Approved by an OWNER/ADMIN: the routine step, or the credential's hosts.
	for _, c := range []httpGateCase{
		{v2: true, approve: partnerURL, pipeline: "p1", url: partnerURL},
		{v2: true, set: `allowed_hosts = '["api.partner.com"]'`, pipeline: "p1", url: partnerURL},
	} {
		if got, err, _ := pipelineGateResolveHTTP(t, c); err != nil || got != "tok-gate" {
			t.Fatalf("%+v: got (%q, %v), want the value", c, got, err)
		}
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
