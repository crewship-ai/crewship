package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// An install from the old Compose file lost its audit keyring on every
// recreate and never set CREWSHIP_OWNER_EMAIL. After the upgrade the instance
// chain tail no longer authenticates, so chained instance records (a new CLI
// token, instance admin changes) are refused until someone attests a new
// segment. Without a configured owner that someone is an instance
// administrator, and the record says on what authority (#5985).
func TestInstanceResealWithoutConfiguredOwnerAfterKeyLoss(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("6", 64))
	_, oldPath, err := journal.EnsureSigningKeys(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.SigningKeysPathEnv, oldPath)
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	if err := auditInstance(t.Context(), nil, f.db, "upgrade.history", "instance", "", "", nil); err != nil {
		t.Fatal(err)
	}
	// The keyring is lost: the next start makes a new one.
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("7", 64))
	_, newPath, err := journal.EnsureSigningKeys(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.SigningKeysPathEnv, newPath)
	if got := f.do(f.boss, "POST", "/api/v1/auth/cli-token", `{"name":"before"}`); got.Code == 200 {
		t.Fatal("a CLI token was recorded on an instance chain whose tail does not authenticate")
	}

	head := f.do(f.boss, "GET", "/api/v1/admin/audit/head?scope=instance", "")
	if head.Code != 200 {
		t.Fatalf("instance admin head: HTTP%d %s", head.Code, head.Body.String())
	}
	var tail struct {
		Seq  int64  `json:"tail_seq"`
		Hash string `json:"tail_hash"`
	}
	if err := json.Unmarshal(head.Body.Bytes(), &tail); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"scope":"instance","expected_tail_seq":%d,"expected_tail_hash":%q,"reason":"Keyring lost before the data root moved into the volume"}`, tail.Seq, tail.Hash)

	// Someone who is not an instance administrator may not attest it, and
	// neither may a suspended one.
	if got := f.do(f.wsAdmin, "POST", "/api/v1/admin/audit/reseal", body); got.Code != 403 {
		t.Fatalf("workspace admin resealed the instance chain: HTTP%d", got.Code)
	}
	mustExec(t, f.db, `UPDATE users SET suspended_at='2026-12-01' WHERE id='boss'`)
	if got := f.do(f.boss, "POST", "/api/v1/admin/audit/reseal", body); got.Code == 200 {
		t.Fatal("a suspended instance admin resealed the instance chain")
	}
	mustExec(t, f.db, `UPDATE users SET suspended_at=NULL WHERE id='boss'`)

	if got := f.do(f.boss, "POST", "/api/v1/admin/audit/reseal", body); got.Code != 200 {
		t.Fatalf("instance admin reseal: HTTP%d %s", got.Code, got.Body.String())
	}
	var actor, metadata sql.NullString
	if err := f.db.QueryRow(`SELECT user_id, metadata FROM instance_audit_logs WHERE action='audit.resealed'`).Scan(&actor, &metadata); err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Authority struct{ Basis, Reason string } `json:"authority"`
	}
	if err := json.Unmarshal([]byte(metadata.String), &recorded); err != nil {
		t.Fatal(err)
	}
	if actor.String != "boss" || recorded.Authority.Basis != "instance_admin" || recorded.Authority.Reason != "no instance owner configured" {
		t.Errorf("reseal record actor=%q authority=%+v, want boss on the instance-admin basis", actor.String, recorded.Authority)
	}
	// The verifier accepts the checkpoint as it is.
	keys, err := journal.SigningKeysForContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	res, err := journal.VerifyInstanceAuditWithKeys(t.Context(), f.db, keys)
	if err != nil || !res.ContinuationVerified || res.HistoricalStatus != "historical_unverified" {
		t.Errorf("instance verify after the instance-admin checkpoint: %+v %v", res, err)
	}
	if got := f.do(f.boss, "POST", "/api/v1/auth/cli-token", `{"name":"after"}`); got.Code != 200 {
		t.Errorf("CLI token after the instance reseal: HTTP%d %s", got.Code, got.Body.String())
	}
}
