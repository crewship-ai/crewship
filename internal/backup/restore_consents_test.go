package backup

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

// One row of every table that has a rule, as open as it can be, that is not
// here today. "gone" means the restore does not write it.
func TestEveryRuleForARowThatIsNotHere(t *testing.T) {
	const gone, now, unset = "gone", "now", "unset"
	cases := map[string]struct {
		row  map[string]any
		want any
	}{
		"workspace_mcp_servers":         {map[string]any{"enabled": 1}, map[string]any{"enabled": 0}},
		"crew_mcp_servers":              {map[string]any{"enabled": 1}, map[string]any{"enabled": 0}},
		"hooks_config":                  {map[string]any{"enabled": 1}, map[string]any{"enabled": 0}},
		"notification_channels":         {map[string]any{"enabled": 1}, map[string]any{"enabled": 0}},
		"backup_destinations":           {map[string]any{"enabled": 1}, map[string]any{"enabled": 0}},
		"crews":                         {map[string]any{"network_mode": "free", "allowed_domains": "x.test", "allow_private_endpoints": 1, "mcp_config_json": "{}"}, map[string]any{"network_mode": unset, "allowed_domains": unset, "allow_private_endpoints": unset, "mcp_config_json": unset}},
		"page_panels":                   {map[string]any{"producer_designated_by_user_id": "u"}, map[string]any{"producer_designated_by_user_id": nil, "producer_retired_at": now}},
		"page_rule_authors":             {map[string]any{"page_id": "p", "set_by_user_id": "u"}, map[string]any{"set_by_user_id": nil, "set_by_agent_id": nil}},
		"pipelines":                     {map[string]any{}, map[string]any{"publication_withdrawn_at": now}},
		"attachments":                   {map[string]any{"shared_crew_id": "c"}, map[string]any{"shared_crew_id": nil}},
		"mission_comments":              {map[string]any{"guest_visible": 1, "guest_project_id": "p"}, map[string]any{"guest_visible": 0, "guest_project_id": nil}},
		"craft_agent_created_documents": {map[string]any{"page_id": "p"}, map[string]any{"edits_off_at": now}},
		"artifact_data_collections":     {map[string]any{"page_id": "p", "hidden_from_clients": 0}, map[string]any{"hidden_from_clients": 1}},
		"artifact_data_documents":       {map[string]any{"page_id": "p", "awaits_show": 0, "shown_at": "2026-01-01", "shown_by_user_id": "u"}, map[string]any{"awaits_show": 1, "shown_at": nil, "shown_by_user_id": nil}},
		"crew_network_requests":         {map[string]any{"state": "active"}, map[string]any{"state": "revoked"}},
		"credential_rotations":          {map[string]any{"old_value": "sealed", "status": "ACTIVE"}, map[string]any{"old_value": "", "status": "CANCELLED"}},
		"pipeline_waitpoints":           {map[string]any{"status": "pending", "callback_token_hash": "h", "pipeline_run_id": "r"}, map[string]any{"status": "pending", "callback_token_hash": nil}},
		"credential_folders":            {map[string]any{"reveal_policy": "admins"}, map[string]any{"reveal_policy": "nobody"}},
	}
	for table, rule := range missingRules {
		if rule.state == RestoredNot {
			cases[table] = struct {
				row  map[string]any
				want any
			}{map[string]any{}, gone}
		} else if cases[table].want == nil {
			t.Errorf("%s has a rule and no case here", table)
		}
	}
	db := openMigratedDBCov(t)
	for _, table := range slices.Sorted(maps.Keys(cases)) {
		t.Run(table, func(t *testing.T) {
			c := cases[table]
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			row := maps.Clone(c.row)
			keys, err := tx.Query(`SELECT name FROM pragma_table_info(?) WHERE pk>0`, table)
			if err != nil {
				t.Fatal(err)
			}
			for keys.Next() {
				var key string
				if err := keys.Scan(&key); err != nil {
					t.Fatal(err)
				}
				if row[key] == nil {
					row[key] = "missing-" + key
				}
			}
			if err := keys.Close(); err != nil {
				t.Fatal(err)
			}
			dump, left := &DBDump{Tables: map[string][]map[string]any{table: {row}}}, map[string]int{}
			changes, err := (&todaysRights{}).askAgain(t.Context(), tx, dump, left)
			if err != nil {
				t.Fatal(err)
			}
			if len(changes) != 1 || changes[0].Count != 1 || changes[0].State != missingRules[table].state {
				t.Errorf("the list is %+v", changes)
			}
			if c.want == gone {
				if len(dump.Tables[table]) != 0 || left[table] != 1 {
					t.Errorf("the row comes back: %+v", dump.Tables[table])
				}
				return
			}
			if len(dump.Tables[table]) != 1 {
				t.Fatal("the row does not come back")
			}
			for column, want := range c.want.(map[string]any) {
				got, has := dump.Tables[table][0][column]
				switch want {
				case now:
					if fmt.Sprint(got) == "<nil>" || got == "" {
						t.Errorf("%s is not set", column)
					}
				case unset:
					if has {
						t.Errorf("%s is %v, want the default", column, got)
					}
				default:
					if got != want {
						t.Errorf("%s is %v, want %v", column, got, want)
					}
				}
			}
		})
	}
}

// A step that was settled here must not wait again.
func TestASettledStepDoesNotWaitAgain(t *testing.T) {
	db := openMigratedDBCov(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TEMP TABLE pipeline_runs AS SELECT 'run-here' AS id`); err != nil {
		t.Fatal(err)
	}
	dump := &DBDump{Tables: map[string][]map[string]any{"pipeline_waitpoints": {
		{"token": "settled", "status": "pending", "pipeline_run_id": "run-here"},
		{"token": "comes", "status": "pending", "pipeline_run_id": "run-gone"},
		{"token": "over", "status": "approved", "pipeline_run_id": "run-here"},
	}}}
	if _, err := (&todaysRights{}).askAgain(t.Context(), tx, dump, map[string]int{}); err != nil {
		t.Fatal(err)
	}
	var stay []string
	for _, row := range dump.Tables["pipeline_waitpoints"] {
		stay = append(stay, rowString(row, "token"))
	}
	if !slices.Equal(stay, []string{"comes", "over"}) {
		t.Errorf("steps %q come back", stay)
	}
}

func restoreTx(t *testing.T, statements ...string) *sql.Tx {
	t.Helper()
	db := openMigratedDBCov(t)
	seedCovWorkspace(t, db, "tx")
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	return tx
}

// An artifact that came or went between the first look and the write stops the
// restore: what was left out or kept for it would be wrong.
func TestAnArtifactThatChangesMeanwhileStopsTheRestore(t *testing.T) {
	tx := restoreTx(t, `CREATE TEMP TABLE pages AS SELECT 'here' AS id`,
		`CREATE TEMP TABLE workspace_members AS SELECT 'ws' AS workspace_id,'author' AS user_id,'trusted' AS access_mode`,
		`CREATE TEMP TABLE users AS SELECT 'author' AS id,NULL AS suspended_at`)
	coming := func(id string) *DBDump {
		return &DBDump{Tables: map[string][]map[string]any{"pages": {{"id": id, "owner_user_id": "author"}}}}
	}
	left := coming("gone")
	left.Tables["pages"][0]["owner_user_id"] = "somebody who left"
	for name, c := range map[string]struct {
		kept string
		dump *DBDump
		want error
	}{
		"nothing changed":  {"here", coming("gone"), nil},
		"a kept one left":  {"deleted-now", coming("gone"), ErrArtifactsChanged},
		"a missing one is": {"here", coming("here"), ErrArtifactsChanged},
		"the author left":  {"here", left, ErrArtifactsChanged},
	} {
		if err := (&keptArtifacts{workspace: "ws", pages: map[string]bool{c.kept: true}}).stillSo(t.Context(), tx, c.dump); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// Without a record of who set a rule the server would take the author of the
// version. On a returning artifact the rule waits for somebody here instead,
// and the versions still say who wrote them.
func TestReturningArtifactHasRulesNobodyApproved(t *testing.T) {
	tx := restoreTx(t, `CREATE TEMP TABLE pages AS SELECT 'here' AS id`)
	spec := `{"spec":{"panels":[{"id":"a","owner":"crew/x","public":true},{"id":"b","owner":"crew/x","public":true},{"id":"c"}]}}`
	version := func(page string) map[string]any {
		return map[string]any{"page_id": page, "author_user_id": "u"}
	}
	var doc pages.Document
	if err := json.Unmarshal([]byte(spec), &doc); err != nil {
		t.Fatal(err)
	}
	rules := pages.RulesOf(&doc)
	if len(rules) != 2 {
		t.Fatalf("the artifact has %d rules", len(rules))
	}
	dump := &DBDump{Tables: map[string][]map[string]any{
		"pages":             {{"id": "here", "spec_json": spec}, {"id": "returns", "spec_json": spec}, {"id": "half", "spec_json": spec}, {"id": "plain", "spec_json": "{}"}},
		"page_versions":     {version("here"), version("returns"), version("half"), version("plain")},
		"page_rule_authors": {{"page_id": "half", "panel_id": "a", "kind": rules[0].Kind, "fingerprint": rules[0].Fingerprint, "set_by_user_id": "u"}},
	}}
	if err := holdUnrecordedRules(t.Context(), tx, dump, primaryKeys{"pages": {"id"}}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range dump.Tables["page_rule_authors"] {
		got = append(got, fmt.Sprint(row["page_id"], " ", row["panel_id"], " ", row["set_by_user_id"]))
	}
	if want := []string{"half a u", "returns a <nil>", "returns b <nil>", "half b <nil>"}; !slices.Equal(got, want) {
		t.Errorf("records are %q, want %q", got, want)
	}
	for _, row := range dump.Tables["page_versions"] {
		if row["author_user_id"] != "u" {
			t.Errorf("%v lost the author of a version", row["page_id"])
		}
	}
}
