package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

const covCredIDException = "ccredexc0000000000000aaa"

func covStubExceptionCredential(s *clitest.StubServer) {
	s.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []map[string]string{
		{"id": covCredIDException, "name": "legacy-db"},
	}))
}

func TestCredentialExceptionApprove_SendsReasonAndShowsMode(t *testing.T) {
	stub := covStub(t)
	covResetFlags(t, credExceptionApproveCmd)
	covStubExceptionCredential(stub)
	path := "/api/v1/credentials/" + covCredIDException + "/agent-delivery/exception"
	stub.OnPut(path, clitest.JSONResponse(200, map[string]any{
		"credential_id":   covCredIDException,
		"agent_delivery":  "exception",
		"reason":          "vendor CLI reads env",
		"approved_by":     "user-1",
		"approved_at":     "2026-12-05T10:00:00Z",
		"delivery_mode":   "EXCEPTION",
		"delivery_reason": "admin_exception",
	}))
	if err := credExceptionApproveCmd.Flags().Set("reason", "  vendor CLI reads env  "); err != nil {
		t.Fatal(err)
	}

	out := covCaptureStdoutCli3(t, func() {
		if err := credExceptionApproveCmd.RunE(credExceptionApproveCmd, []string{"legacy-db"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	calls := stub.CallsFor("PUT", path)
	if len(calls) != 1 {
		t.Fatalf("PUT calls = %d, want 1", len(calls))
	}
	var body map[string]string
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["reason"] != "vendor CLI reads env" {
		t.Errorf("reason sent = %q, want the trimmed reason", body["reason"])
	}
	if len(stub.CallsFor("DELETE", path)) != 0 {
		t.Error("approve must not call DELETE")
	}
	for _, want := range []string{"EXCEPTION", "vendor CLI reads env"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestCredentialExceptionApprove_RequiresReason(t *testing.T) {
	stub := covStub(t)
	covResetFlags(t, credExceptionApproveCmd)
	covStubExceptionCredential(stub)
	if err := credExceptionApproveCmd.Flags().Set("reason", "   "); err != nil {
		t.Fatal(err)
	}
	err := credExceptionApproveCmd.RunE(credExceptionApproveCmd, []string{"legacy-db"})
	if err == nil || !strings.Contains(err.Error(), "--reason") {
		t.Fatalf("err = %v, want a --reason error", err)
	}
	if n := len(stub.CallsFor("PUT", "/api/v1/credentials/"+covCredIDException+"/agent-delivery/exception")); n != 0 {
		t.Fatalf("PUT calls = %d, want none without a reason", n)
	}
}

func TestCredentialExceptionRevoke_DeletesAndEmitsJSON(t *testing.T) {
	stub := covStub(t)
	covStubExceptionCredential(stub)
	flagFormat = "json"
	path := "/api/v1/credentials/" + covCredIDException + "/agent-delivery/exception"
	stub.OnDelete(path, clitest.JSONResponse(200, map[string]any{
		"credential_id":   covCredIDException,
		"agent_delivery":  "",
		"delivery_mode":   "REFUSED",
		"delivery_reason": "no_protected_path",
	}))

	out := covCaptureStdoutCli3(t, func() {
		if err := credExceptionRevokeCmd.RunE(credExceptionRevokeCmd, []string{"legacy-db"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	if n := len(stub.CallsFor("DELETE", path)); n != 1 {
		t.Fatalf("DELETE calls = %d, want 1", n)
	}
	var got credentialExceptionOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if got.CredentialID != covCredIDException || got.DeliveryMode != "REFUSED" {
		t.Errorf("got %+v", got)
	}
}

func TestCrewCredentialModes_ListsModesAndPointsAtException(t *testing.T) {
	stub := covStub(t)
	covStubReadinessCrew(stub)
	stub.OnGet("/api/v1/crews/"+covCrewIDReadiness+"/credential-modes", clitest.JSONResponse(200, map[string]any{
		"crew_id":        covCrewIDReadiness,
		"mcp_gateway_v1": true,
		"summary":        map[string]int{"PROTECTED": 1, "EXCEPTION": 0, "REFUSED": 1},
		"credentials": []map[string]any{
			{"credential_id": "c1", "name": "legacy-db", "type": "SECRET", "delivery_mode": "REFUSED",
				"delivery_reason": "no_protected_path", "delivery_consumers": []string{"agent_env"}, "agent_delivery_exception": nil},
			{"credential_id": "c2", "name": "anthropic", "type": "API_KEY", "delivery_mode": "PROTECTED",
				"delivery_reason": "sidecar", "delivery_consumers": []string{"sidecar_proxy"}, "agent_delivery_exception": nil},
		},
	}))

	out := covCaptureStdoutCli3(t, func() {
		if err := crewCredentialModesCmd.RunE(crewCredentialModesCmd, []string{"ops"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	for _, want := range []string{"1 protected, 0 exception, 1 refused", "legacy-db", "REFUSED", "agent_env", "credential exception approve"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestCrewCredentialModes_EmptyIsJSONArray(t *testing.T) {
	stub := covStub(t)
	covStubReadinessCrew(stub)
	flagFormat = "json"
	stub.OnGet("/api/v1/crews/"+covCrewIDReadiness+"/credential-modes", clitest.JSONResponse(200, map[string]any{
		"crew_id": covCrewIDReadiness, "summary": map[string]int{}, "credentials": nil,
	}))
	out := covCaptureStdoutCli3(t, func() {
		if err := crewCredentialModesCmd.RunE(crewCredentialModesCmd, []string{"ops"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	if !strings.Contains(out, `"credentials": []`) {
		t.Errorf("empty credentials must render as []:\n%s", out)
	}
}

func TestIntegrationBindingApprovals_ListsApprovalState(t *testing.T) {
	stub := covStub(t)
	stub.OnGet("/api/v1/integrations/binding-approvals", clitest.JSONResponse(200, []map[string]any{
		{"id": "bind-1", "agent_id": "a1", "agent_name": "builder", "mcp_server_id": "s1", "mcp_server_scope": "crew",
			"server_name": "linear", "server_display_name": "Linear", "server_endpoint_origin": "https://mcp.linear.app",
			"credential_id": "c1", "credential_name": "linear-key", "enabled": true, "credential_approval": "origin_not_approved"},
		{"id": "bind-2", "agent_id": "a1", "agent_name": "builder", "mcp_server_id": "s2", "mcp_server_scope": "workspace",
			"server_name": "local", "server_endpoint_origin": "", "credential_id": "c2", "credential_name": "tool-key",
			"enabled": true, "credential_approval": "approved"},
	}))
	out := covCaptureStdoutCli3(t, func() {
		if err := intgBindingApprovalsCmd.RunE(intgBindingApprovalsCmd, nil); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	for _, want := range []string{"bind-1", "builder", "Linear", "linear-key", "https://mcp.linear.app", "origin_not_approved", "(stdio)", "approved"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if n := len(stub.CallsFor("GET", "/api/v1/integrations/binding-approvals")); n != 1 {
		t.Fatalf("GET calls = %d, want 1", n)
	}
}

// Security review 6, finding 4: the CLI crew view shows the peer-query and
// crew-service lines, in the table output and in -f json, so a PROTECTED key
// delivered in plaintext on those paths (flag off) is visible.
func TestCrewCredentialModes_ShowsPeerQueryAndCrewServiceLines(t *testing.T) {
	body := map[string]any{
		"crew_id": covCrewIDReadiness,
		"summary": map[string]int{"PROTECTED": 1, "EXCEPTION": 0, "REFUSED": 0},
		"credentials": []map[string]any{
			{"credential_id": "c2", "name": "anthropic", "type": "API_KEY", "delivery_mode": "PROTECTED",
				"delivery_reason": "sidecar", "delivery_consumers": []string{"sidecar_proxy"}, "agent_delivery_exception": nil,
				"delivery_peer_query":   map[string]string{"consumer": "peer_query_agent_env", "mode": "REFUSED", "reason": "no_protected_path", "outcome": "warned"},
				"delivery_crew_service": map[string]string{"consumer": "crew_service", "mode": "REFUSED", "reason": "no_protected_path", "outcome": "warned"}},
		},
	}
	stub := covStub(t)
	covStubReadinessCrew(stub)
	stub.OnGet("/api/v1/crews/"+covCrewIDReadiness+"/credential-modes", clitest.JSONResponse(200, body))
	out := covCaptureStdoutCli3(t, func() {
		if err := crewCredentialModesCmd.RunE(crewCredentialModesCmd, []string{"ops"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	for _, want := range []string{
		"anthropic – agent-to-agent queries: delivered in plaintext into the queried agent's environment",
		"anthropic – crew services: delivered in plaintext to the service image, with a warning in the audit timeline; refused once credentials.delivery_v2 is on",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}

	stub2 := covStub(t)
	covStubReadinessCrew(stub2)
	stub2.OnGet("/api/v1/crews/"+covCrewIDReadiness+"/credential-modes", clitest.JSONResponse(200, body))
	flagFormat = "json"
	out = covCaptureStdoutCli3(t, func() {
		if err := crewCredentialModesCmd.RunE(crewCredentialModesCmd, []string{"ops"}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	var got crewCredentialModesOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	c := got.Credentials[0]
	if c.DeliveryPeerQuery == nil || c.DeliveryPeerQuery.Outcome != "warned" || c.DeliveryCrewService == nil || c.DeliveryCrewService.Consumer != "crew_service" {
		t.Fatalf("json lost the lines: %+v", c)
	}
}
