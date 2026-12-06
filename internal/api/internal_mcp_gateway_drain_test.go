package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// D8: records read out of a crew runtime's audit spool before crewshipd stops
// it land in mcp_tool_calls exactly once, with the endpoint's validation.

func (f mcpGwFixture) spoolLine(t *testing.T, rec map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"rec": rec})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func (f mcpGwFixture) rec(event, phase, agent string, extra map[string]any) map[string]any {
	r := map[string]any{"event_id": event, "phase": phase, "workspace_id": f.ws, "crew_id": f.crew, "agent_id": agent,
		"run_id": f.run, "mcp_server_id": "srv-1", "mcp_server_scope": "workspace", "tool_name": "echo", "credential_id": "cred-1"}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func (f mcpGwFixture) rows(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.db.Query(`SELECT id, status FROM mcp_tool_calls ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			t.Fatal(err)
		}
		if _, dup := out[id]; dup {
			t.Fatalf("mcp_tool_calls holds %s twice", id)
		}
		out[id] = status
	}
	return out
}

func TestMCPGatewayAuditSpoolSink_StoresPendingExactlyOnce(t *testing.T) {
	f := newMCPGwFixture(t)
	// evt-1: the intent reached crewshipd before the stop, the result did not.
	if code := f.audit(t, f.rec("evt-1", "intent", f.agent, nil)); code != http.StatusCreated {
		t.Fatalf("pre-delivery: %d", code)
	}
	spool := f.spoolLine(t, f.rec("evt-1", "intent", f.agent, nil)) +
		`{"ack":"evt-1/intent"}` + "\n" +
		f.spoolLine(t, f.rec("evt-1", "result", f.agent, map[string]any{"status": "success", "duration_ms": 7})) +
		// evt-2: neither phase reached crewshipd.
		f.spoolLine(t, f.rec("evt-2", "intent", f.other, nil)) +
		f.spoolLine(t, f.rec("evt-2", "result", f.other, map[string]any{"status": "error", "error_code": "upstream_error"})) +
		// evt-3: a call in flight when the container went away.
		f.spoolLine(t, f.rec("evt-3", "intent", f.agent, nil)) +
		`{"rec":{"event_id":"evt-4","pha` // torn final line
	sink := NewMCPGatewayAuditSpoolSink(f.db, nil)
	if err := sink(context.Background(), f.crew, []byte(spool)); err != nil {
		t.Fatalf("drain: %v", err)
	}
	want := map[string]string{"evt-1": "success", "evt-2": "error", "evt-3": "error"}
	got := f.rows(t)
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for id, st := range want {
		if got[id] != st {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	}
	var msg string
	_ = f.db.QueryRow(`SELECT error_message FROM mcp_tool_calls WHERE id = 'evt-3'`).Scan(&msg)
	if !strings.HasPrefix(msg, "in_flight") {
		t.Fatalf("evt-3 must stay marked in flight, got %q", msg)
	}

	// The drain raced the sidecar: the sidecar delivers the same records
	// afterwards, and the provider may drain the same spool again.
	f.audit(t, f.rec("evt-2", "intent", f.other, nil))
	f.audit(t, f.rec("evt-2", "result", f.other, map[string]any{"status": "error", "error_code": "upstream_error"}))
	if err := sink(context.Background(), f.crew, []byte(spool)); err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if again := f.rows(t); len(again) != len(want) || again["evt-1"] != "success" || again["evt-2"] != "error" || again["evt-3"] != "error" {
		t.Fatalf("duplicate delivery changed the store: %v", again)
	}
}

// The spool is trusted no further than the endpoint trusts a crew-bound
// sidecar token: other workspaces, other crews and agents outside the crew are
// dropped, the crew is taken from the container, valid records still land.
func TestMCPGatewayAuditSpoolSink_RefusesForeignRecords(t *testing.T) {
	f := newMCPGwFixture(t)
	mustExec(t, f.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-sib', ?, 'Sib', 'sib')`, f.ws)
	mustExec(t, f.db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('agent-sib', ?, 'crew-sib', 'Sib', 'agent-sib')`, f.ws)
	spool := f.spoolLine(t, f.rec("foreign-ws", "intent", f.agent, map[string]any{"workspace_id": "ws-other"})) +
		f.spoolLine(t, f.rec("foreign-crew", "intent", "agent-sib", map[string]any{"crew_id": "crew-sib"})) +
		f.spoolLine(t, f.rec("sibling-agent", "intent", "agent-sib", map[string]any{"crew_id": ""})) +
		f.spoolLine(t, f.rec("bad-phase", "bogus", f.agent, nil)) +
		f.spoolLine(t, f.rec("ok", "intent", f.agent, map[string]any{"crew_id": ""}))
	if err := NewMCPGatewayAuditSpoolSink(f.db, nil)(context.Background(), f.crew, []byte(spool)); err != nil {
		t.Fatalf("drain: %v", err)
	}
	got := f.rows(t)
	if len(got) != 1 || got["ok"] == "" {
		t.Fatalf("rows = %v, want only the valid record", got)
	}
	var crew string
	_ = f.db.QueryRow(`SELECT crew_id FROM mcp_tool_calls WHERE id = 'ok'`).Scan(&crew)
	if crew != f.crew {
		t.Fatalf("crew = %q, want the container's crew %q", crew, f.crew)
	}
}

// A store failure is returned so the provider keeps the runtime (and the
// spool) instead of stopping it.
func TestMCPGatewayAuditSpoolSink_StoreFailureIsReturned(t *testing.T) {
	f := newMCPGwFixture(t)
	mustExec(t, f.db, `CREATE TRIGGER mcp_audit_fail BEFORE INSERT ON mcp_tool_calls BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	err := NewMCPGatewayAuditSpoolSink(f.db, nil)(context.Background(), f.crew, []byte(f.spoolLine(t, f.rec("evt-x", "intent", f.agent, nil))))
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("drain err = %v, want the store failure", err)
	}
}
