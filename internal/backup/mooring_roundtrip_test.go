package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestMooringBackupPreservesConfirmedStateWithoutRunMandates(t *testing.T) {
	source := openMigratedDBCov(t)
	workspace, _ := seedCovWorkspace(t, source, "mooring-roundtrip")
	other, _ := seedCovWorkspace(t, source, "mooring-foreign")
	seed := func(ws, page, owner, text string) {
		t.Helper()
		if _, e := source.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'OWNER')`, "member-"+page, ws, owner); e != nil {
			t.Fatal(e)
		}
		if _, e := source.Exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,private_audience,spec_json) VALUES(?,?,?,?,?,1,'{}')`, page, ws, page, "Generic", owner); e != nil {
			t.Fatal(e)
		}
		snapshot, _ := json.Marshal(map[string]string{"text": text})
		if _, e := source.Exec(`INSERT INTO mooring_documents(workspace_id,page_id,app_id,rev,generation,snapshot) VALUES(?,?,'hello',1,1,?)`, ws, page, string(snapshot)); e != nil {
			t.Fatal(e)
		}
	}
	seed(workspace, "mooring-portable", "u_cov_mooring-roundtrip", "initial")
	seed(other, "mooring-foreign", "u_cov_mooring-foreign", "must not leak")
	tx, e := source.BeginTx(t.Context(), nil)
	if e != nil {
		t.Fatal(e)
	}
	manifest, e := mooring.Application("hello")
	if e != nil {
		t.Fatal(e)
	}
	request := mooring.Request{MutationID: "confirmed", BaseRev: 1, Generation: 1, Command: "set", Arguments: json.RawMessage(`{"text":"Durable český content"}`)}
	receipt, e := (mooring.JSONStorage{}).Commit(t.Context(), tx, "mooring-portable", "user:u_cov_mooring-roundtrip", manifest, request)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e = source.Exec(`INSERT INTO mooring_intents(page_id,mandate_id,run_id,human_user_id,page_version,policy_version,generation,base_rev,command,fingerprint) VALUES('mooring-portable','source-live-mandate','source-live-run','u_cov_mooring-roundtrip',1,1,1,2,'set','retained')`); e != nil {
		t.Fatal(e)
	}
	if _, e = source.Exec(`INSERT INTO mooring_session_owners(page_id,workspace_id,application_id,owner_id,generation,token_hash,boot_id,expires_ns) VALUES('mooring-portable',?,'hello','source-live-owner',7,?,'source-boot',9223372036854775807)`, workspace, bytes.Repeat([]byte{1}, 32)); e != nil {
		t.Fatal(e)
	}

	if _, e := source.Exec(`INSERT INTO mooring_delivery_gates(id,page_id,workspace_id,application_id,participant_ref,owner_id,owner_generation,owner_token_hash,permission_version,boot_id,expires_ns,renewal_nonce) VALUES('source-live-gate','mooring-portable',?,'hello','source-live-participant','source-live-owner',7,?,'1','source-boot',9223372036854775807,'source-live-nonce')`, workspace, bytes.Repeat([]byte{2}, 32)); e != nil {
		t.Fatal(e)
	}
	if _, e := source.Exec(`INSERT INTO mooring_delivery_barriers(id,page_id,workspace_id,application_id,participant_ref,cutoff_ordinal) SELECT 'source-live-barrier',page_id,workspace_id,application_id,participant_ref,ordinal FROM mooring_delivery_gates WHERE id='source-live-gate'`); e != nil {
		t.Fatal(e)
	}
	// Check both replacement entry points before exporting. Global/offline
	// replacement and slug-matched workspace replacement must retain issued
	// delivery evidence; unrelated workspaces remain eligible.
	for _, ids := range [][]string{nil, {workspace}} {
		if e := rejectMooringDeliveryTargetReplacement(t.Context(), source, ids); !errors.Is(e, ErrMooringDeliveryTargetReplacement) {
			t.Fatal("issued delivery target accepted", ids, e)
		}
	}
	if e := rejectMooringDeliveryTargetReplacement(t.Context(), source, []string{other}); e != nil {
		t.Fatal("unrelated workspace refused", e)
	}
	var slug string
	if e := source.QueryRow(`SELECT slug FROM workspaces WHERE id=?`, workspace).Scan(&slug); e != nil {
		t.Fatal(e)
	}
	if e := rejectPrivateArtifactWorkspaceReplacement(t.Context(), source, "different-incoming-id", slug, ReplaceOptions{DiscardWorkbooks: true}); !errors.Is(e, ErrMooringDeliveryTargetReplacement) {
		t.Fatal("slug-matched delivery target accepted", e)
	}
	guardTx, e := source.BeginTx(t.Context(), nil)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = guardTx.Exec(`DELETE FROM mooring_delivery_gates`); e != nil {
		t.Fatal(e)
	}
	if e = rejectMooringDeliveryTargetReplacement(t.Context(), guardTx, []string{workspace}); !errors.Is(e, ErrMooringDeliveryTargetReplacement) {
		t.Fatal("barrier-only delivery evidence discarded", e)
	}
	if e = guardTx.Rollback(); e != nil {
		t.Fatal(e)
	}
	dump, e := DumpWorkspace(t.Context(), source, workspace)
	if e != nil {
		t.Fatal(e)
	}
	for name, incoming := range map[string]*DBDump{
		"scope anchor":       {WorkspaceID: workspace},
		"workspace row":      {Tables: map[string][]map[string]any{"workspaces": {{"id": workspace}}}},
		"partial Page":       {Tables: map[string][]map[string]any{"pages": {{"id": "mooring-portable"}}}},
		"scoped partial row": {Tables: map[string][]map[string]any{"page_grants": {{"workspace_id": workspace}}}},
	} {
		hookCalled := false
		_, err := RestoreDumpTxHooks(t.Context(), source, incoming, &RestoreDumpHooks{PreInsert: func(context.Context, *sql.Tx) error {
			hookCalled = true
			return nil
		}})
		if !errors.Is(err, ErrMooringDeliveryTargetReplacement) || hookCalled {
			t.Fatal("restore admission did not preserve delivery before hooks", name, err, hookCalled)
		}
	}
	var issued int
	if e := source.QueryRow(`SELECT COUNT(*) FROM mooring_delivery_gates WHERE id='source-live-gate'`).Scan(&issued); e != nil || issued != 1 {
		t.Fatal("refused restores changed issued evidence", issued, e)
	}
	if len(dump.Tables["mooring_delivery_gates"]) != 0 || len(dump.Tables["mooring_delivery_barriers"]) != 0 || len(dump.Tables["mooring_documents"]) != 1 || len(dump.Tables["mooring_receipts"]) != 1 || len(dump.Tables["mooring_intents"]) != 0 || len(dump.Tables["mooring_session_owners"]) != 0 {
		t.Fatalf("confirmed content omitted or live authority leaked: documents=%d receipts=%d intents=%d", len(dump.Tables["mooring_documents"]), len(dump.Tables["mooring_receipts"]), len(dump.Tables["mooring_intents"]))
	}
	raw, e := json.Marshal(dump)
	if e != nil || strings.Contains(string(raw), "must not leak") || strings.Contains(string(raw), "source-live-run") || strings.Contains(string(raw), "source-live-owner") || strings.Contains(string(raw), "source-live-gate") || strings.Contains(string(raw), "source-live-barrier") {
		t.Fatal("backup crossed workspace or authority boundary", e)
	}
	destination := openMigratedDBCov(t)
	if e = RestoreDump(t.Context(), destination, dump); e != nil {
		t.Fatal(e)
	}
	var rev, generation, count int
	var snapshot, packet string
	if e = destination.QueryRow(`SELECT rev,generation,snapshot FROM mooring_documents WHERE page_id='mooring-portable'`).Scan(&rev, &generation, &snapshot); e != nil || rev != 2 || generation != 1 || !strings.Contains(snapshot, "Durable český content") {
		t.Fatalf("confirmed state lost: %d %d %s %v", rev, generation, snapshot, e)
	}
	if e = destination.QueryRow(`SELECT receipt FROM mooring_receipts WHERE page_id='mooring-portable' AND mutation_id='confirmed'`).Scan(&packet); e != nil {
		t.Fatal(e)
	}
	expected, _ := json.Marshal(receipt)
	if packet != string(expected) {
		t.Fatal("durable receipt changed on restore")
	}
	if e = destination.QueryRow(`SELECT COUNT(*) FROM mooring_intents`).Scan(&count); e != nil || count != 0 {
		t.Fatal("live mandate restored", count, e)
	}
	if e = destination.QueryRow(`SELECT count(*) FROM mooring_session_owners`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("runtime owner restored: %d %v", count, e)
	}
	// Fresh authorization is still required by the host. Restored durable storage
	// keeps exact idempotence evidence rather than reapplying a confirmed command.
	tx, e = destination.BeginTx(t.Context(), &sql.TxOptions{})
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	replayed, e := (mooring.JSONStorage{}).Commit(t.Context(), tx, "mooring-portable", "user:u_cov_mooring-roundtrip", manifest, request)
	if e != nil || replayed != receipt {
		t.Fatalf("confirmed mutation replay changed: %#v %v", replayed, e)
	}
	request.Arguments = json.RawMessage(`{"text":"different content"}`)
	if _, e = (mooring.JSONStorage{}).Commit(t.Context(), tx, "mooring-portable", "user:u_cov_mooring-roundtrip", manifest, request); e != mooring.ErrConflict {
		t.Fatalf("restored nonce accepted different payload: %v", e)
	}
	state, e := (mooring.JSONStorage{}).Read(t.Context(), tx, "mooring-portable")
	if e != nil || state.Rev != 2 || string(state.Snapshot) != snapshot {
		t.Fatalf("replay altered restored state: %#v %v", state, e)
	}
}
