package api

import (
	"net/http"
	"strings"
	"testing"
)

// allow_codex_outer_sandbox is deprecated: it is stored for compatibility and
// carries no extra authority or audit. Tool-enabled Codex always uses the crew
// container boundary.
func TestCrewCodexOuterSandboxIsAcceptedWithoutEffect(t *testing.T) {
	h, db, user, ws := covCruNewCrew(t)
	crew := seedCrewRow(t, db, "outer-crew", ws, "Outer fixture", "outer-fixture")
	for _, body := range []string{`{"allow_codex_outer_sandbox":true}`, `{"allow_codex_outer_sandbox":false}`} {
		rr := covCruDoUpdate(h, crew, user, ws, "OWNER", body)
		if rr.Code != http.StatusOK {
			t.Fatalf("update %s: %d %s", body, rr.Code, rr.Body.String())
		}
		var enabled bool
		if err := db.QueryRow(`SELECT allow_codex_outer_sandbox FROM crews WHERE id=?`, crew).Scan(&enabled); err != nil {
			t.Fatal(err)
		}
		if enabled != strings.Contains(body, "true") {
			t.Fatal("deprecated value was not stored")
		}
	}
	var raw string
	if err := db.QueryRow(`SELECT metadata FROM audit_logs WHERE entity_id=? AND action='crew.update' ORDER BY created_at DESC LIMIT 1`, crew).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, `"codex_outer_sandbox":`) {
		t.Fatalf("deprecated field audited as consent: %s", raw)
	}
	// Adding the field never changes who may send an otherwise identical update.
	for _, role := range []string{"MANAGER", "MEMBER"} {
		plain := covCruDoUpdate(h, crew, user, ws, role, `{"description":"same"}`).Code
		with := covCruDoUpdate(h, crew, user, ws, role, `{"description":"same","allow_codex_outer_sandbox":true}`).Code
		if plain != with {
			t.Fatalf("%s: plain update %d, with deprecated field %d", role, plain, with)
		}
	}
}
