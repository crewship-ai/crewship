package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/services"
)

// A new crew whose slug has a separator among its first three characters gets a
// clean issue prefix; every other crew keeps deriving it from the slug.
func TestNewCrewIssuePrefix(t *testing.T) {
	for slug, want := range map[string]any{
		"qa-noc": "QAN", "a_b_c": "ABC", "x-1": "X1", "r--d": "RD",
		"engineering": nil, "ops": nil, "data-team": nil,
	} {
		if got := newCrewIssuePrefix(slug); got != want {
			t.Errorf("newCrewIssuePrefix(%q) = %v, want %v", slug, got, want)
		}
	}
}

func TestCreateCrew_FirstIssueOfAHyphenatedCrewReadsCleanly(t *testing.T) {
	h, db, userID, wsID := covCruNewCrew(t)
	rr := httptest.NewRecorder()
	h.Create(rr, withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/crews", strings.NewReader(`{"name":"QA NOC","slug":"qa-noc"}`)), userID, wsID, "OWNER"))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rr.Code, rr.Body.String())
	}
	// A crew made before this change keeps the identifiers it already gives out.
	seedCrewRow(t, db, "crew-before", wsID, "QA Old", "qa-old")
	var newID string
	if err := db.QueryRow(`SELECT id FROM crews WHERE slug = 'qa-noc'`).Scan(&newID); err != nil {
		t.Fatal(err)
	}
	for crewID, want := range map[string]string{newID: "QAN-1", "crew-before": "QA--1"} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := nextIssueIdentifierTx(t.Context(), tx, wsID, crewID)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("first issue of %s = %s, want %s", crewID, got, want)
		}
	}
}

func TestSetup_FirstCrewGetsACleanIssuePrefix(t *testing.T) {
	withTokenProbeSkipped(t)
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	seedTestWorkspace(t, db, userID)
	h := NewOnboardingHandler(db, services.NewOnboardingService(db, testLogger(), generateCUID), testLogger())
	w := httptest.NewRecorder()
	h.Setup(w, cov2OnbSetupReq(userID, `{"crew_name":"My Team","agent_name":"Eva"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup = %d: %s", w.Code, w.Body.String())
	}
	var prefix string
	if err := db.QueryRow(`SELECT COALESCE(issue_prefix, '') FROM crews WHERE slug = 'my-team'`).Scan(&prefix); err != nil {
		t.Fatal(err)
	}
	if prefix != "MYT" {
		t.Errorf("issue prefix = %q, want MYT", prefix)
	}
}
