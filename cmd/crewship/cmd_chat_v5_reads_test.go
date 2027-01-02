package main

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// The read-only Chat v5 commands against a stub server: each sends its
// route and prints what the handler returns (shapes from agent_card.go,
// proxy_attachments.go DownloadAgentChatAttachment and
// pipeline_cost_estimate.go).

const cardAgentID = "cagentcardcardcardcard"

func TestAgentCardCmd_ReadsTheCard(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	stub.OnGet("/api/v1/agents/"+cardAgentID+"/card", clitest.JSONResponse(200, map[string]any{
		"agent_id": cardAgentID, "adapter": "claude_code", "model": "sonnet", "provider": "ANTHROPIC",
		"runtime_version": "2.1.0", "runtime_version_at": "2026-12-01T10:00:00Z", "tool_profile": nil,
		"tools":  []map[string]any{{"name": "github", "display_name": "GitHub", "scope": "crew"}},
		"memory": map[string]any{"state": "available", "count": 4, "last_updated_at": "2026-12-01T09:00:00Z"},
		"skills": []map[string]any{{"name": "pricing", "display_name": "Pricing", "slug": "pricing", "enabled": false}},
	}))

	out := humanOut(t, func() error { return agentCardCmd.RunE(agentCardCmd, []string{"atlas"}) })
	for _, want := range []string{"claude_code · sonnet · ANTHROPIC", "2.1.0", "github", "4 entries", "pricing (off)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	doc, ok := jsonOut(t, func() error { return agentCardCmd.RunE(agentCardCmd, []string{"atlas"}) }).(map[string]any)
	if !ok || doc["runtime_version"] != "2.1.0" || doc["agent_id"] != cardAgentID {
		t.Errorf("json output = %#v", doc)
	}
	if len(stub.CallsFor(http.MethodGet, "/api/v1/agents/"+cardAgentID+"/card")) != 2 {
		t.Errorf("card route not called twice: %#v", stub.Calls())
	}
}

func TestChatAttachmentsGetCmd_WritesTheFile(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	path := "/api/v1/agents/" + cardAgentID + "/chats/c_abc123/attachments/att_1"
	stub.OnGet(path, func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte("the bytes"), "application/octet-stream"
	})
	t.Cleanup(func() {
		for _, name := range []string{"agent", "out"} {
			_ = chatAttachmentsGetCmd.Flags().Set(name, "")
		}
		_ = chatAttachmentsGetCmd.Flags().Set("force", "false")
	})

	dir := t.TempDir()
	out := filepath.Join(dir, "saved.bin")
	_ = chatAttachmentsGetCmd.Flags().Set("agent", "atlas")
	_ = chatAttachmentsGetCmd.Flags().Set("out", out)
	if err := chatAttachmentsGetCmd.RunE(chatAttachmentsGetCmd, []string{"c_abc123", "att_1"}); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got, _ := os.ReadFile(out); string(got) != "the bytes" {
		t.Errorf("file = %q", got)
	}
	// An existing file is kept unless --force.
	if err := chatAttachmentsGetCmd.RunE(chatAttachmentsGetCmd, []string{"c_abc123", "att_1"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second get without --force: %v", err)
	}
	_ = chatAttachmentsGetCmd.Flags().Set("force", "true")
	if err := chatAttachmentsGetCmd.RunE(chatAttachmentsGetCmd, []string{"c_abc123", "att_1"}); err != nil {
		t.Errorf("get --force: %v", err)
	}
	// -f json reports what was saved as a document, not the human line.
	doc, ok := jsonOut(t, func() error {
		return chatAttachmentsGetCmd.RunE(chatAttachmentsGetCmd, []string{"c_abc123", "att_1"})
	}).(map[string]any)
	if !ok || doc["path"] != out || doc["bytes"] != float64(len("the bytes")) || doc["attachment_id"] != "att_1" {
		t.Errorf("json output = %#v", doc)
	}
	if n := len(stub.CallsFor(http.MethodGet, path)); n != 4 {
		t.Errorf("attachment route called %d times, want 4", n)
	}
}

func TestChatAttachmentsGetCmd_NotFoundIsAnError(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	stub.OnGet("/api/v1/agents/"+cardAgentID+"/chats/c_abc123/attachments/att_gone", clitest.ErrorResponse(404, "Attachment not found"))
	t.Cleanup(func() {
		_ = chatAttachmentsGetCmd.Flags().Set("agent", "")
		_ = chatAttachmentsGetCmd.Flags().Set("out", "")
	})
	_ = chatAttachmentsGetCmd.Flags().Set("agent", "atlas")
	_ = chatAttachmentsGetCmd.Flags().Set("out", filepath.Join(t.TempDir(), "x"))
	if err := chatAttachmentsGetCmd.RunE(chatAttachmentsGetCmd, []string{"c_abc123", "att_gone"}); err == nil {
		t.Fatal("404 must be an error")
	}
}

func TestAttachmentFileName_StaysInTheDirectory(t *testing.T) {
	cases := map[string]string{
		`attachment; filename="report.pdf"`:    "report.pdf",
		`inline; filename="../../etc/passwd"`:  "passwd",
		`attachment; filename="..\\..\\x.txt"`: "x.txt",
		``:                                     "att_1",
		`attachment; filename=".."`:            "att_1",
	}
	for header, want := range cases {
		if got := attachmentFileName(header, "att_1"); got != want {
			t.Errorf("attachmentFileName(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestRoutineCostEstimateCmd_PrintsEstimateAndUnknownSteps(t *testing.T) {
	stub := covSetupCli5(t)
	path := "/api/v1/workspaces/" + covWSCli5 + "/pipelines/monthly-report/cost-estimate"
	stub.OnGet(path, clitest.JSONResponse(200, map[string]any{
		"estimate_usd": 0.0421, "method": "recent_runs", "sample_runs": 5, "basis": "Average of the last 5 finished runs of this routine.",
	}))
	out := humanOut(t, func() error { return routineCostEstimateCmd.RunE(routineCostEstimateCmd, []string{"monthly-report"}) })
	if !strings.Contains(out, "$0.0421 per run") || !strings.Contains(out, "last 5 finished runs") {
		t.Errorf("output = %q", out)
	}

	stub.OnGet(path, clitest.JSONResponse(200, map[string]any{
		"estimate_usd": nil, "method": "unknown", "sample_runs": 0, "basis": "Some steps have no recorded runs to estimate from.", "unknown_steps": []string{"draft", "review"},
	}))
	out = humanOut(t, func() error { return routineCostEstimateCmd.RunE(routineCostEstimateCmd, []string{"monthly-report"}) })
	if !strings.Contains(out, "Estimate: unknown") || !strings.Contains(out, "draft, review") {
		t.Errorf("output = %q", out)
	}
	doc, ok := jsonOut(t, func() error { return routineCostEstimateCmd.RunE(routineCostEstimateCmd, []string{"monthly-report"}) }).(map[string]any)
	if !ok || doc["method"] != "unknown" {
		t.Errorf("json output = %#v", doc)
	}
}

func TestChatArtifactsAudienceCmd_SendsPagesAndExplainsReasons(t *testing.T) {
	stub := covSetupCli5(t)
	path := "/api/v1/chats/c_abc123/artifacts-audience"
	stub.OnGet(path, clitest.JSONResponse(200, map[string]any{
		"audience_confirmed": false, "crew_name": "Research", "outside_readers": 3,
		"reasons": []string{"agent_files_workspace_readable", "page_shared_beyond_chat"},
	}))
	t.Cleanup(func() {
		_ = chatArtifactsAudienceCmd.Flags().Lookup("page").Value.(interface{ Replace([]string) error }).Replace(nil)
	})
	_ = chatArtifactsAudienceCmd.Flags().Set("page", "pg_1")
	_ = chatArtifactsAudienceCmd.Flags().Set("page", "pg_2")
	out := humanOut(t, func() error { return chatArtifactsAudienceCmd.RunE(chatArtifactsAudienceCmd, []string{"c_abc123"}) })
	for _, want := range []string{"Not confirmed", "Outside readers: 3", "shared beyond this chat"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	calls := stub.CallsFor(http.MethodGet, path)
	if len(calls) != 1 {
		t.Fatalf("calls = %#v", calls)
	}
	if q, err := url.ParseQuery(calls[0].Query); err != nil || strings.Join(q["page_id"], ",") != "pg_1,pg_2" {
		t.Errorf("query = %q", calls[0].Query)
	}
}

func TestChatArtifactsAudienceCmd_RefusesMoreThanTenPages(t *testing.T) {
	covSetupCli5(t)
	flag := chatArtifactsAudienceCmd.Flags().Lookup("page")
	t.Cleanup(func() { _ = flag.Value.(interface{ Replace([]string) error }).Replace(nil) })
	_ = flag.Value.(interface{ Replace([]string) error }).Replace(strings.Split("a,b,c,d,e,f,g,h,i,j,k", ","))
	if err := chatArtifactsAudienceCmd.RunE(chatArtifactsAudienceCmd, []string{"c_abc123"}); err == nil || !strings.Contains(err.Error(), "at most 10") {
		t.Fatalf("err = %v", err)
	}
}
