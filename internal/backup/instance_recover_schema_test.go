package backup

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

func TestCheckBundleSchemaKnown(t *testing.T) {
	known := database.MaxKnownMigrationVersion()
	if err := checkBundleSchemaKnown(nil, ""); err != nil {
		t.Fatalf("an empty ledger is not refused here: %v", err)
	}
	if err := checkBundleSchemaKnown([]int{1, known}, "nightly-a"); err != nil {
		t.Fatalf("a bundle at this binary's schema must recover: %v", err)
	}
	err := checkBundleSchemaKnown([]int{1, known + 1, known}, "nightly-newer")
	if !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("a newer schema must be refused with ErrSchemaTooOld, got %v", err)
	}
	for _, want := range []string{"nightly-newer", "newer one"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not say %q", err, want)
		}
	}
}
