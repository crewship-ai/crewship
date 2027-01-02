package pipeline

import (
	"strings"
	"testing"
)

// The origin of a message is written together with the deletion of its run.
func TestSweepRunRetention_KeepsInboxOriginsWithTheDeletion(t *testing.T) {
	db := openRetentionTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	seedExpiredRuns(t, db, "pln_a", 2)
	for _, q := range []string{
		`UPDATE pipeline_runs SET triggered_via='webhook'`,
		`INSERT INTO inbox_items VALUES('of-0','ws_a','message','pln_a-0000:tell','{"subkind":"routine_update","pipeline_run_id":"pln_a-0000"}')`,
		`INSERT INTO inbox_items VALUES('of-1','ws_a','run_needs_human','pln_a-0001','{"context":{"run":"pln_a-0001"}}')`,
		`INSERT INTO inbox_items VALUES('elsewhere','ws_b','message','pln_a-0000:tell','{"subkind":"routine_update","pipeline_run_id":"pln_a-0000"}')`,
		`INSERT INTO inbox_items VALUES('broken','ws_a','message','pln_a-0000:broken','{')`,
		`CREATE TRIGGER blocked BEFORE DELETE ON pipeline_runs WHEN OLD.id='pln_a-0001' BEGIN SELECT RAISE(ABORT,'interrupted'); END`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	marked := func() string {
		t.Helper()
		var ids string
		if err := db.QueryRow(`SELECT COALESCE(group_concat(id||'='||json_extract(payload_json,'$.run_origin')),'') FROM (SELECT * FROM inbox_items WHERE json_valid(payload_json) AND payload_json LIKE '%run_origin%' ORDER BY id)`).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if _, err := SweepRunRetention(t.Context(), db, nil, "ws_a", 90, 0); err == nil || marked() != "" || countRuns(t, db, `1=1`) != 2 {
		t.Fatalf("interrupted deletion: %v, origins %q, %d runs", err, marked(), countRuns(t, db, `1=1`))
	}
	if _, err := db.Exec(`DROP TRIGGER blocked`); err != nil {
		t.Fatal(err)
	}
	if n, err := SweepRunRetention(t.Context(), db, nil, "ws_a", 90, 0); err != nil || n != 2 {
		t.Fatalf("deleted %d, %v", n, err)
	}
	want := []string{`of-0={"run":"pln_a-0000","shared":true}`, `of-1={"run":"pln_a-0001","shared":true}`}
	if got := marked(); got != strings.Join(want, ",") {
		t.Errorf("origins %s, want %v", got, want)
	}
}
