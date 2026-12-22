package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// A server that already calculates Sheets and has a stored decision for a whole
// Sheet: the calculation results stay, the decision is not carried over, and
// the new table takes one per person, editor and purpose. The recorded agent
// runs keep their rows and still end.
func TestSheetConfirmationsMigrationUpgradesAStoredDecision(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "sheet-confirmations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const oldConfirmations = 20261222050000
	if err := applyMigrationsUpTo(ctx, db.DB, oldConfirmations, logger); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('sc-a','a@example.test'),('sc-b','b@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('sc-ws','SC','sc')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('sc-crew','sc-ws','SC','sc')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('sc-agent','sc-ws','sc-crew','SC','sc')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('sc-page','sc-ws','sheet','Sheet','sc-a','{}')`,
		`INSERT INTO sheet_recalculations(page_id,workspace_id,source_sha256,state,reason,cells,kept,created_at,updated_at) VALUES('sc-page','sc-ws','0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef','incomplete','functions','["Sheet1!B1"]',1,'2026-12-22T05:00:00Z','2026-12-22T05:00:00Z')`,
		`INSERT INTO sheet_calculation_confirmations(page_id,workspace_id,user_id,reason,cells,kept,created_at) VALUES('sc-page','sc-ws','sc-a','functions','["Sheet1!B1"]',1,'2026-12-22T06:00:00Z')`,
		`INSERT INTO artifact_unattended_runs(run_id,workspace_id,crew_id,agent_id,trigger_type,capability_sha256,created_at,expires_at) VALUES('sc-run','sc-ws','sc-crew','sc-agent','ROUTINE','0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef','2026-12-22T06:00:00Z','2026-12-22T08:00:00Z')`,
	} {
		exec(q)
	}

	for range 2 { // a restart applies nothing twice
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}

	var state, cells, evaluatedBy string
	if err := db.QueryRowContext(ctx, `SELECT state,cells,evaluated_by FROM sheet_recalculations WHERE page_id='sc-page'`).Scan(&state, &cells, &evaluatedBy); err != nil || evaluatedBy != "" || state != "incomplete" || cells != `["Sheet1!B1"]` {
		t.Fatalf("calculation result: %q %q %v", state, cells, err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sheet_calculation_confirmations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("an earlier decision was carried over: %d %v", n, err)
	}
	for _, who := range []string{`'sc-a','one','edit'`, `'sc-a','one','share'`, `'sc-a','two','edit'`, `'sc-b','one','edit'`} {
		exec(`INSERT INTO sheet_calculation_confirmations(page_id,workspace_id,user_id,editor,purpose,source_sha256,version,created_at) VALUES('sc-page','sc-ws',` + who + `,'0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',1,'2026-12-22T13:00:00Z')`)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sheet_calculation_confirmations(page_id,workspace_id,user_id,editor,purpose,source_sha256,version,created_at) VALUES('sc-page','sc-ws','sc-b','one','other','0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',1,'2026-12-22T13:00:00Z')`); err == nil {
		t.Fatal("an unknown purpose was stored")
	}
	exec(`UPDATE artifact_unattended_runs SET ended_at='2026-12-22T07:00:00Z' WHERE run_id='sc-run'`)
	exec(`DELETE FROM pages WHERE id='sc-page'`)
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sheet_calculation_confirmations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("decisions outlived their Sheet: %d %v", n, err)
	}
}
