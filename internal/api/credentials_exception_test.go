package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The agent-delivery exception (PRD §1 "Výjimka", D3, M-03, M-04): only an
// OWNER or ADMIN, acting as a person, may approve it; it needs a reason; it is
// refused for SEALED and handle_only credentials; every set and clear is in
// the credential's audit timeline.

const exceptionPath = "/api/v1/credentials/c-gh/agent-delivery/exception"

type exceptionRig struct {
	modeRig
	admin, manager, viewer, scoped string
}

func seedExceptionRig(t *testing.T) exceptionRig {
	t.Helper()
	rig := seedModeRig(t)
	db := rig.r.db
	// Start from no exception: the mode rig pre-approves c-gh.
	execOrFatal(t, db, `UPDATE credentials SET agent_delivery='', agent_delivery_reason='', agent_delivery_by='', agent_delivery_at='' WHERE id='c-gh'`)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, handle_only, created_by, created_at, updated_at)
		VALUES ('c-handle', ?, 'HANDLE', 'enc', 'SECRET', 'NONE', 'WORKSPACE', 'ACTIVE', 1, 'test-user-id', datetime('now'), datetime('now'))`, rig.wsID)
	out := exceptionRig{modeRig: rig}
	out.admin = seedRoleMemberToken(t, db, rig.wsID, "exc-admin", "ADMIN", "excadmin00000000000000000")
	out.manager = seedRoleMemberToken(t, db, rig.wsID, "exc-manager", "MANAGER", "excmanager000000000000000")
	out.viewer = seedRoleMemberToken(t, db, rig.wsID, "exc-viewer", "VIEWER", "excviewer0000000000000000")
	out.scoped = seedRoleMemberToken(t, db, rig.wsID, "exc-scoped", "ADMIN", "excscoped0000000000000000")
	execOrFatal(t, db, `UPDATE cli_tokens SET scopes = '["credentials:write"]' WHERE id = 'clt-exc-scoped'`)
	return out
}

func storedException(t *testing.T, rig exceptionRig, credID string) (delivery, reason, by, at string) {
	t.Helper()
	if err := rig.r.db.QueryRow(`SELECT agent_delivery, agent_delivery_reason, agent_delivery_by, agent_delivery_at FROM credentials WHERE id = ?`, credID).
		Scan(&delivery, &reason, &by, &at); err != nil {
		t.Fatal(err)
	}
	return
}

type exceptionAuditRow struct {
	action, reason, prevReason, changedBy string
}

func exceptionAuditRows(t *testing.T, rig exceptionRig, credID string) []exceptionAuditRow {
	t.Helper()
	rows, err := rig.r.db.Query(`SELECT metadata_json FROM credential_audit WHERE credential_id = ? AND event_type = ? ORDER BY occurred_at, rowid`,
		credID, string(AuditEventAgentDeliveryException))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []exceptionAuditRow
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		s := func(k string) string { v, _ := m[k].(string); return v }
		out = append(out, exceptionAuditRow{s("action"), s("reason"), s("previous_reason"), s("changed_by")})
	}
	return out
}

// M-04: VIEWER, MEMBER and MANAGER are refused by the route's declared role;
// a scoped token (not a person) is refused even for an ADMIN; ADMIN and OWNER
// pass. Nothing is written by a refused caller.
func TestAgentDeliveryException_Roles(t *testing.T) {
	rig := seedExceptionRig(t)
	body := `{"reason":"the vendor CLI reads it from env"}`
	for name, tok := range map[string]string{
		"viewer": rig.viewer, "member": rig.member, "manager": rig.manager, "scoped admin token": rig.scoped, "anonymous": "",
	} {
		for _, method := range []string{"PUT", "DELETE"} {
			res := hostsReq(t, rig.r, method, tok, exceptionPath, body)
			if res.code != http.StatusForbidden && res.code != http.StatusUnauthorized {
				t.Errorf("%s %s: status %d, want 401/403 (%s)", name, method, res.code, res.body)
			}
		}
	}
	if d, _, _, _ := storedException(t, rig, "c-gh"); d != "" {
		t.Fatalf("a refused caller changed agent_delivery to %q", d)
	}
	if n := len(exceptionAuditRows(t, rig, "c-gh")); n != 0 {
		t.Fatalf("a refused caller wrote %d audit rows", n)
	}

	for name, tok := range map[string]string{"admin": rig.admin, "owner": rig.ownerTok} {
		res := hostsReq(t, rig.r, "PUT", tok, exceptionPath, body)
		if res.code != http.StatusOK {
			t.Fatalf("%s set: %d %s", name, res.code, res.body)
		}
		res = hostsReq(t, rig.r, "DELETE", tok, exceptionPath, "")
		if res.code != http.StatusOK {
			t.Fatalf("%s clear: %d %s", name, res.code, res.body)
		}
	}
}

// D3: an exception without a reason is not an exception.
func TestAgentDeliveryException_ReasonRequired(t *testing.T) {
	rig := seedExceptionRig(t)
	for _, body := range []string{``, `{}`, `{"reason":null}`, `{"reason":""}`, `{"reason":"   \n\t"}`,
		`{"reason":"` + strings.Repeat("x", agentDeliveryReasonMax+1) + `"}`, `nope`} {
		res := hostsReq(t, rig.r, "PUT", rig.ownerTok, exceptionPath, body)
		if res.code != http.StatusBadRequest {
			t.Errorf("body %.40q: status %d, want 400 (%s)", body, res.code, res.body)
		}
	}
	if d, _, _, _ := storedException(t, rig, "c-gh"); d != "" {
		t.Fatalf("agent_delivery changed without a reason: %q", d)
	}
}

// M-03: SEALED is never an exception (422, nothing stored, nothing audited);
// handle_only is never delivered as a value (422).
func TestAgentDeliveryException_RefusedForSealedAndHandleOnly(t *testing.T) {
	rig := seedExceptionRig(t)
	for _, id := range []string{"c-sealed", "c-handle"} {
		res := hostsReq(t, rig.r, "PUT", rig.ownerTok, "/api/v1/credentials/"+id+"/agent-delivery/exception", `{"reason":"please"}`)
		if res.code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status %d, want 422 (%s)", id, res.code, res.body)
		}
		if d, _, _, _ := storedException(t, rig, id); d != "" {
			t.Fatalf("%s: agent_delivery = %q after a refused approval", id, d)
		}
		if n := len(exceptionAuditRows(t, rig, id)); n != 0 {
			t.Fatalf("%s: %d audit rows after a refused approval", id, n)
		}
	}
}

// A stored exception that predates sealing does not survive it: the mode of a
// SEALED credential with agent_delivery='exception' is REFUSED.
func TestAgentDeliveryException_SealingOverridesStoredException(t *testing.T) {
	rig := seedExceptionRig(t)
	if res := hostsReq(t, rig.r, "PUT", rig.ownerTok, exceptionPath, `{"reason":"needed"}`); res.code != 200 {
		t.Fatalf("set: %d %s", res.code, res.body)
	}
	execOrFatal(t, rig.r.db, `UPDATE credentials SET sensitivity='SEALED' WHERE id='c-gh'`)
	var one credentialResponse
	if code := modeGet(t, rig.modeRig, rig.ownerTok, "/api/v1/credentials/c-gh", &one); code != 200 {
		t.Fatalf("get: %d", code)
	}
	if one.DeliveryMode != "REFUSED" {
		t.Fatalf("sealed credential with a stored exception is %s, want REFUSED", one.DeliveryMode)
	}
}

// M-04: set, change and clear are each one audit row in the credential's
// timeline (reason, previous reason, actor), plus an audit_logs row; the
// stored columns and the computed mode follow; a no-op is not an event.
func TestAgentDeliveryException_SetChangeClearAudited(t *testing.T) {
	rig := seedExceptionRig(t)

	res := hostsReq(t, rig.r, "PUT", rig.admin, exceptionPath, `{"reason":"  vendor CLI reads env  "}`)
	if res.code != http.StatusOK {
		t.Fatalf("set: %d %s", res.code, res.body)
	}
	var out agentDeliveryExceptionResponse
	if err := json.Unmarshal([]byte(res.body), &out); err != nil {
		t.Fatal(err)
	}
	if out.AgentDelivery != "exception" || out.Reason != "vendor CLI reads env" || out.ApprovedBy != "exc-admin" ||
		out.ApprovedAt == "" || out.DeliveryMode != "EXCEPTION" {
		t.Fatalf("set response = %+v", out)
	}
	if d, reason, by, at := storedException(t, rig, "c-gh"); d != "exception" || reason != "vendor CLI reads env" || by != "exc-admin" || at == "" {
		t.Fatalf("stored = %q %q %q %q", d, reason, by, at)
	}

	// Same reason again: no event.
	if res := hostsReq(t, rig.r, "PUT", rig.admin, exceptionPath, `{"reason":"vendor CLI reads env"}`); res.code != 200 {
		t.Fatalf("repeat: %d", res.code)
	}
	// New reason: one "changed" event.
	if res := hostsReq(t, rig.r, "PUT", rig.ownerTok, exceptionPath, `{"reason":"still needed for the deploy CLI"}`); res.code != 200 {
		t.Fatalf("change: %d", res.code)
	}
	res = hostsReq(t, rig.r, "DELETE", rig.admin, exceptionPath, "")
	if res.code != http.StatusOK {
		t.Fatalf("clear: %d %s", res.code, res.body)
	}
	out = agentDeliveryExceptionResponse{}
	_ = json.Unmarshal([]byte(res.body), &out)
	if out.AgentDelivery != "" || out.Reason != "" || out.DeliveryMode != "REFUSED" {
		t.Fatalf("clear response = %+v", out)
	}
	if d, reason, by, at := storedException(t, rig, "c-gh"); d != "" || reason != "" || by != "" || at != "" {
		t.Fatalf("stored after clear = %q %q %q %q", d, reason, by, at)
	}
	// Clearing again: no event.
	if res := hostsReq(t, rig.r, "DELETE", rig.admin, exceptionPath, ""); res.code != 200 {
		t.Fatalf("repeat clear: %d", res.code)
	}

	got := exceptionAuditRows(t, rig, "c-gh")
	want := []exceptionAuditRow{
		{"set", "vendor CLI reads env", "", "exc-admin"},
		{"changed", "still needed for the deploy CLI", "vendor CLI reads env", "test-user-id"},
		{"cleared", "", "still needed for the deploy CLI", "exc-admin"},
	}
	if len(got) != len(want) {
		t.Fatalf("audit rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("audit row %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	var n int
	if err := rig.r.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = 'credential.agent_delivery_exception' AND entity_id = 'c-gh'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("audit_logs rows = %d, want 3", n)
	}

	// The credential's timeline route shows the event.
	tl := hostsReq(t, rig.r, "GET", rig.ownerTok, "/api/v1/credentials/c-gh/audit", "")
	if tl.code != 200 || !strings.Contains(tl.body, string(AuditEventAgentDeliveryException)) {
		t.Fatalf("timeline: %d %s", tl.code, tl.body)
	}
}

// Tenancy: an id from another workspace (or none) is 404 and writes nothing.
func TestAgentDeliveryException_UnknownCredentialIs404(t *testing.T) {
	rig := seedExceptionRig(t)
	execOrFatal(t, rig.r.db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-foreign', 'F', 'f')`)
	execOrFatal(t, rig.r.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, created_by, created_at, updated_at)
		VALUES ('c-foreign', 'ws-foreign', 'X', 'enc', 'SECRET', 'NONE', 'WORKSPACE', 'ACTIVE', 'test-user-id', datetime('now'), datetime('now'))`)
	for _, id := range []string{"nope", "c-foreign"} {
		for _, m := range []string{"PUT", "DELETE"} {
			res := hostsReq(t, rig.r, m, rig.ownerTok, "/api/v1/credentials/"+id+"/agent-delivery/exception", `{"reason":"x"}`)
			if res.code != http.StatusNotFound {
				t.Fatalf("%s %s: %d, want 404", m, id, res.code)
			}
		}
	}
	if d, _, _, _ := storedException(t, rig, "c-foreign"); d != "" {
		t.Fatalf("foreign credential changed")
	}
}

// The routes are declared in the mutation route table as roleManage, so the
// declared-role middleware (not only the handler) refuses MANAGER and below.
func TestAgentDeliveryException_RoutesDeclaredManage(t *testing.T) {
	rig := seedExceptionRig(t)
	found := map[string]string{}
	for _, mr := range rig.r.mutationRoutes {
		if mr.Pattern == "/api/v1/credentials/{credentialId}/agent-delivery/exception" {
			found[mr.Method] = mr.Role
		}
	}
	if found["PUT"] != roleManage || found["DELETE"] != roleManage {
		t.Fatalf("declared roles = %v, want PUT and DELETE roleManage", found)
	}
}
