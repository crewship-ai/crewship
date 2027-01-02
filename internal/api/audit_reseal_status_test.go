package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// The upgrade from the old Compose file (#5985): the audit keyring is lost,
// so both the workspace and the instance chain refuse appends. The status
// tells members, the OWNER and the instance authority what is wrong and who
// may fix it; the existing head + reseal flow fixes it; afterwards a CLI token
// and an agent run's journal record are admitted again.
func TestAuditResealStatusAfterKeyLossAndReseal(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("6", 64))
	_, oldPath, err := journal.EnsureSigningKeys(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.SigningKeysPathEnv, oldPath)
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	member := seedRoleMemberToken(t, f.db, "ws-old", "mem", "MEMBER", "statusmember000000000000000")
	if err := auditInstance(t.Context(), nil, f.db, "upgrade.history", "instance", "", "", nil); err != nil {
		t.Fatal(err)
	}
	old := journal.NewWriter(f.db, newTestLogger(), journal.WriterOptions{FlushInterval: time.Hour})
	if _, err := old.EmitSync(t.Context(), journal.Entry{WorkspaceID: "ws-old", Type: journal.EntryRunStarted, ActorType: journal.ActorSystem, Summary: "Run before the upgrade"}); err != nil {
		t.Fatal(err)
	}
	old.Close()

	status := func(token string) auditResealStatus {
		t.Helper()
		got := f.do(token, "GET", "/api/v1/audit/reseal-status?workspace_id=ws-old", "")
		if got.Code != 200 {
			t.Fatalf("status: HTTP%d %s", got.Code, got.Body.String())
		}
		var s auditResealStatus
		if err := json.Unmarshal(got.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := status(f.boss); s.Workspace.NeedsReseal || s.Instance == nil || s.Instance.NeedsReseal {
		t.Fatalf("healthy chains reported as needing a reseal: %+v", s)
	}

	// The upgrade recreates the container: a new keyring, the old one gone.
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("7", 64))
	_, newPath, err := journal.EnsureSigningKeys(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.SigningKeysPathEnv, newPath)
	writer := journal.NewWriter(f.db, newTestLogger(), journal.WriterOptions{FlushInterval: time.Hour})
	defer writer.Close()
	f.r.journal = writer
	run := journal.Entry{WorkspaceID: "ws-old", Type: journal.EntryRunStarted, ActorType: journal.ActorSystem, Summary: "Run after the upgrade"}
	if _, err := writer.EmitSync(t.Context(), run); err == nil {
		t.Fatal("an agent run was recorded on a chain whose tail does not authenticate")
	}

	owner := status(f.boss)
	if !owner.Workspace.NeedsReseal || owner.Workspace.Reason != journal.RefusalSigningKeyUnavailable || owner.Workspace.TailSeq != 1 || owner.Workspace.TailAt == "" || !owner.Workspace.CanReseal {
		t.Errorf("OWNER workspace status = %+v", owner.Workspace)
	}
	if owner.WorkspaceName == "" || owner.WorkspaceID != "ws-old" {
		t.Errorf("status names workspace %q %q", owner.WorkspaceID, owner.WorkspaceName)
	}
	if owner.Instance == nil || !owner.Instance.NeedsReseal || owner.Instance.Reason != journal.RefusalSigningKeyUnavailable || !owner.Instance.CanReseal {
		t.Errorf("instance authority's instance status = %+v", owner.Instance)
	}
	// A member sees the workspace state without the authority, and nothing
	// of the instance chain.
	if m := status(member); !m.Workspace.NeedsReseal || m.Workspace.CanReseal || m.Instance != nil {
		t.Errorf("member status = %+v", m)
	}
	if m := f.do(member, "POST", "/api/v1/admin/audit/reseal", fmt.Sprintf(`{"scope":"workspace","workspace_id":"ws-old","expected_tail_seq":%d,"expected_tail_hash":"x","reason":"Member tries to reseal"}`, owner.Workspace.TailSeq)); m.Code != 403 {
		t.Errorf("member reseal: HTTP%d", m.Code)
	}

	// The OWNER flow the UI runs: read the tail, attest with a reason.
	for _, scope := range []string{"instance", "workspace"} {
		path := "/api/v1/admin/audit/head?scope=" + scope
		if scope == "workspace" {
			path += "&workspace_id=ws-old"
		}
		head := f.do(f.boss, "GET", path, "")
		var tail struct {
			Seq  int64  `json:"tail_seq"`
			Hash string `json:"tail_hash"`
		}
		if head.Code != 200 || json.Unmarshal(head.Body.Bytes(), &tail) != nil {
			t.Fatalf("%s head: HTTP%d %s", scope, head.Code, head.Body.String())
		}
		target := ""
		if scope == "workspace" {
			target = `"workspace_id":"ws-old",`
		}
		body := fmt.Sprintf(`{"scope":%q,%s"expected_tail_seq":%d,"expected_tail_hash":%q,"reason":"Audit keyring lost before the data root moved into the volume"}`, scope, target, tail.Seq, tail.Hash)
		if got := f.do(f.boss, "POST", "/api/v1/admin/audit/reseal", body); got.Code != 200 {
			t.Fatalf("%s reseal: HTTP%d %s", scope, got.Code, got.Body.String())
		}
	}

	if s := status(f.boss); s.Workspace.NeedsReseal || s.Workspace.Reason != "" || s.Instance == nil || s.Instance.NeedsReseal {
		t.Errorf("status after both reseals = %+v / %+v", s.Workspace, s.Instance)
	}
	if _, err := writer.EmitSync(t.Context(), run); err != nil {
		t.Errorf("agent run after the reseal: %v", err)
	}
	if got := f.do(f.boss, "POST", "/api/v1/auth/cli-token", `{"name":"after"}`); got.Code != 200 {
		t.Errorf("CLI token after the reseal: HTTP%d %s", got.Code, got.Body.String())
	}
}

func TestAuditResealStatusNeedsAWorkspaceMember(t *testing.T) {
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	if got := f.do(f.boss, "GET", "/api/v1/audit/reseal-status?workspace_id=ws-new", ""); got.Code != 403 {
		t.Errorf("non-member status: HTTP%d", got.Code)
	}
	if got := f.do(f.boss, "GET", "/api/v1/audit/reseal-status", ""); got.Code != 400 {
		t.Errorf("status without a workspace: HTTP%d", got.Code)
	}
}

// On a fresh instance whose admins no earlier request named, the status still
// shows the instance record to its authority.
func TestAuditResealStatusNamesInstanceAdminsOnAFreshInstance(t *testing.T) {
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	mustExec(t, f.db, `UPDATE users SET instance_role=NULL`)
	mustExec(t, f.db, `DELETE FROM app_settings WHERE key=?`, instanceAdminBootstrapKey)
	got := f.do(f.boss, "GET", "/api/v1/audit/reseal-status?workspace_id=ws-old", "")
	var s auditResealStatus
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &s) != nil {
		t.Fatalf("status: HTTP%d %s", got.Code, got.Body.String())
	}
	if s.Instance == nil || !s.Instance.CanReseal {
		t.Errorf("instance authority on a fresh instance sees %+v", s.Instance)
	}
}
