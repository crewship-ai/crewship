package backup

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// Every table that gives access and travels in a bundle has a rule for what a
// restore does with it. A new one fails here until somebody decides.
func TestRestoreHasARuleForEveryAccessTable(t *testing.T) {
	elsewhere := map[string]string{
		"users":                      "people are confirmed, or added suspended (confirmPeople)",
		"agents":                     "the schedule and the address secret (switchOff)",
		"credentials":                "a changed or revoked one stops the restore (restore_revocations.go)",
		"credential_audit":           "a record; it opens nothing by itself",
		"credential_bindings":        "one that is missing or different here stops the restore",
		"credential_crews":           "goes with the credential",
		"agent_credentials":          "one that is missing or different here stops the restore",
		"page_public_tokens":         "always revoked (endedPageLink)",
		"artifact_client_recipients": "always revoked (withoutClientLink)",
		"artifact_client_releases":   "the public link is taken out (withoutClientLink)",
		"workspaces":                 "the workspace is here, and stays as it is (ValidateRestoreTarget)",
		"user_peer_consent":          "what somebody chose about themselves; today's choice stays",
		"credential_fields":          "one that is different here stops the restore",
	}
	for _, table := range database.AccessTables() {
		if _, travels := exportColumnNames[table]; !travels {
			continue
		}
		_, place := placeTables[table]
		_, audience := audiences[table]
		_, opening := openings[table]
		_, starting := selfStarting[table]
		_, missing := missingRules[table]
		rule := slices.Contains(rightsTables, table) || place || audience || opening || starting || missing
		if !rule && elsewhere[table] == "" {
			t.Errorf("%s gives access and a restore has no rule for it", table)
		}
	}
	for table := range elsewhere {
		if !slices.Contains(database.AccessTables(), table) {
			t.Errorf("%s is listed here and no longer gives access", table)
		}
	}
}
