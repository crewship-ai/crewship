package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Crew services (matrix row: crew-service env). A service's environment has
// no run to fail, so every refusal withholds the slot; non-hard refusals are
// enforced only with delivery_v2 (process-wide flag, see
// setProcessCredentialDeliveryV2).
func crewGateRig(t *testing.T, set string, v2 bool) (got map[string]string, rows []map[string]any) {
	t.Helper()
	prev := processCredentialDeliveryV2.Load()
	setProcessCredentialDeliveryV2(v2)
	t.Cleanup(func() { setProcessCredentialDeliveryV2(prev) })
	db, wsID, _ := seedHostBoundRig(t, "free", "", "")
	if set != "" {
		execOrFatal(t, db, `UPDATE credentials SET `+set+` WHERE id = 'hb-cred'`)
	}
	execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('hb-bind', ?, 'hb-cred', 'GH_TOKEN', 'CREW', 'hb-crew')`, wsID)
	got, err := loadCrewDeliveredEnv(t.Context(), db, "hb-crew")
	if err != nil {
		t.Fatal(err)
	}
	return got, deliveryAuditRows(t, db, "hb-cred")
}

// Flag OFF: a plain secret keeps today's behaviour, warned and audited.
func TestCrewServiceDeliveryGate_PlainFlagOffDeliveredAndWarned(t *testing.T) {
	got, rows := crewGateRig(t, "", false)
	if got["GH_TOKEN"] == "" {
		t.Fatalf("GH_TOKEN withheld with delivery_v2 off")
	}
	if len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["consumer"] != string(creddelivery.ConsumerCrewService) {
		t.Errorf("audit = %v, want one warned CREW_SERVICE row", rows)
	}
}

// Flag ON: the same secret is withheld, the service starts without it.
func TestCrewServiceDeliveryGate_PlainFlagOnWithheld(t *testing.T) {
	got, rows := crewGateRig(t, "", true)
	if v, ok := got["GH_TOKEN"]; ok {
		t.Fatalf("GH_TOKEN = %q delivered with delivery_v2 on", v)
	}
	if len(rows) != 1 || rows[0]["outcome"] != "withheld" {
		t.Errorf("audit = %v, want one withheld row", rows)
	}
}

// Flag ON: an admin exception reaches the service and is audited as one.
func TestCrewServiceDeliveryGate_ExceptionDeliveredFlagOn(t *testing.T) {
	got, rows := crewGateRig(t, `agent_delivery = 'exception'`, true)
	if got["GH_TOKEN"] == "" {
		t.Fatalf("excepted GH_TOKEN withheld")
	}
	if len(rows) != 1 || rows[0]["outcome"] != "exception" {
		t.Errorf("audit = %v, want one exception row", rows)
	}
}

// SEALED stays withheld with the flag OFF even with an exception, and is
// audited as a withhold.
func TestCrewServiceDeliveryGate_SealedWithheldFlagOff(t *testing.T) {
	got, rows := crewGateRig(t, `sensitivity = 'SEALED', agent_delivery = 'exception'`, false)
	if _, ok := got["GH_TOKEN"]; ok {
		t.Fatalf("SEALED credential reached the service env")
	}
	if len(rows) != 1 || rows[0]["outcome"] != "withheld" || rows[0]["reason"] != creddelivery.ReasonSealedAgent {
		t.Errorf("audit = %v, want one withheld/sealed row", rows)
	}
}
