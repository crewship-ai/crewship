package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestWordCraftMCPReadRequiresPilotAndHostSelectedAttachment(t *testing.T) {
	t.Run("unselected", func(t *testing.T) { checkWordCraftMCPReadAdmission(t, false) })
	t.Run("selected", func(t *testing.T) { checkWordCraftMCPReadAdmission(t, true) })
}

func checkWordCraftMCPReadAdmission(t *testing.T, selected bool) {
	t.Helper()
	r := newChatRunSheetRigWithWord(t, true, strings.Repeat("b", 64), nil, selected, "word-own")
	r.m.documents.applications["wordcraft"] = craftNativeApplication{Store: mooring.NativeStoreConfig{
		Application: "wordcraft", EngineRevision: strings.Repeat("a", 40),
		EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64),
	}}
	manager := craftsession.NewManager(craftsession.Config{})
	t.Cleanup(manager.Close)
	r.m.config.WordCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	pilot := false
	r.m.config.WordCraftMCPPilot = func(context.Context, string, string) bool { return pilot }
	key := internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, r.a.WorkspaceID, r.a.CrewID)
	token := internaltoken.DeriveAgentRunToken(key, r.a.WorkspaceID, r.a.AgentID, r.a.RunID)
	ctx := context.WithValue(context.WithValue(t.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID)
	call := func(method, params string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/internal/craft-native/wordcraft-mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		r.m.wordCraftMCP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("%s HTTP status %d: %s", method, response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	if got := call("tools/list", "{}"); !strings.Contains(got, "feature_off") {
		t.Fatalf("pilot off admitted run: %s", got)
	}
	pilot = true
	if !selected {
		if got := call("tools/list", "{}"); !strings.Contains(got, "not_attached") {
			t.Fatalf("unselected run admitted: %s", got)
		}
		return
	}
	if got := call("tools/list", "{}"); !strings.Contains(got, "get_text") || !strings.Contains(got, "inspect_document") || strings.Contains(got, "type_text") {
		t.Fatalf("unexpected Word MCP tool catalog: %s", got)
	}
	// Claude Code sends request metadata in params._meta: the read tools
	// must get past the tool parser with it (no engine runs in this rig, so
	// the call ends at the engine, never at capability_unavailable).
	for _, params := range []string{
		`{"name":"get_text","arguments":{},"_meta":{"claudecode/toolUseId":"toolu_1"}}`,
		`{"name":"inspect_document","_meta":{"progressToken":7}}`,
	} {
		if got := call("tools/call", params); strings.Contains(got, gridCraftMCPCapabilityUnavailable) {
			t.Fatalf("read tool with _meta refused by the parser: %s: %s", params, got)
		}
	}
	for _, params := range []string{
		`{"name":"type_text","arguments":{"text":"x"}}`,
		`{"name":"get_text","arguments":{"doc":2}}`,
		`{"name":"get_text","arguments":{},"extra":1}`,
		`{"name":"inspect_document","arguments":{},"_meta":{},"cursor":"x"}`,
	} {
		if got := call("tools/call", params); !strings.Contains(got, gridCraftMCPCapabilityUnavailable) {
			t.Fatalf("unexpected result for %s: %s", params, got)
		}
	}
	task := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/internal/craft-native/task", nil)
	task.Header.Set("Authorization", "Bearer "+token)
	if _, _, err := r.m.bindTool(task); err == nil {
		t.Fatal("Word MCP run credential opened the task receiver")
	}
	if _, err := r.m.attachChatRunEntryForApplication(r.ctx(), r.a, sha256.Sum256([]byte(token)), "gridcraft"); err == nil {
		t.Fatal("attached Word document passed the Sheet attachment check")
	}
}

func TestWordCraftMCPAttachmentConsentIsExplicitAndPilotScoped(t *testing.T) {
	r := newChatRunSheetRigWithWord(t, true, strings.Repeat("b", 64), []byte(`{"blocks":[]}`), false)
	pages, db := r.f.pages, r.f.rig.db
	key := artifacts.VersionKey{WorkspaceID: r.a.WorkspaceID, PageID: "word-own"}
	versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := versions.Apply(t.Context(), key, artifacts.VersionRequest{
		BaseVersion: 1, EntryPoint: "document.json",
		Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: []byte(`{"blocks":[1]}`)}},
	}, func(context.Context, *sql.Tx) (string, error) { return "user:" + r.a.HumanUserID, nil }); err != nil {
		t.Fatal(err)
	}
	attached := []string{key.PageID}
	stale := map[string]int64{key.PageID: 1}
	if err := pages.RecordArtifactRefConsent(t.Context(), r.f.receipt, r.a.MessageID, attached, nil, stale); err != nil {
		t.Fatalf("pilot-off attachment refused: %v", err)
	}
	var consent sql.NullInt64
	if err := db.QueryRow(`SELECT consent_version FROM artifact_message_refs WHERE message_id=? AND page_id=?`, r.a.MessageID, key.PageID).Scan(&consent); err != nil || consent.Valid {
		t.Fatalf("pilot-off attachment granted write consent: %v %v", consent, err)
	}
	pages.wordCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
	if err := pages.CheckArtifactRefVersions(t.Context(), r.f.receipt, attached, stale); err != nil {
		t.Fatalf("ordinary Word attachment treated as write consent: %v", err)
	}
	if err := pages.CheckArtifactRefConsent(t.Context(), r.f.receipt, attached, nil, stale); !errors.Is(err, chatbridge.ErrWordArtifactConsentStale) {
		t.Fatalf("enabled pilot did not refuse stale Word consent: %v", err)
	}
	if err := pages.CheckArtifactRefConsent(t.Context(), r.f.receipt, attached, nil, map[string]int64{key.PageID: 2}); err != nil {
		t.Fatalf("current Word consent refused: %v", err)
	}
}

func TestWordCraftMCPRefusesWordConsentOnSheet(t *testing.T) {
	r := newChatRunSheetRig(t, true)
	pages := r.f.pages
	id := "sheet-own"
	refs, explicitWord := []string{id}, map[string]int64{id: 1}
	if err := pages.CheckArtifactRefConsent(t.Context(), r.f.receipt, refs, nil, explicitWord); !errors.Is(err, errArtifactRefUnavailable) {
		t.Fatalf("Word consent passed Sheet precheck: %v", err)
	}
	if err := pages.RecordArtifactRefConsent(t.Context(), r.f.receipt, r.a.MessageID, refs, nil, explicitWord); !errors.Is(err, errArtifactRefUnavailable) {
		t.Fatalf("Word consent passed Sheet record: %v", err)
	}
	var count int
	if err := r.f.rig.db.QueryRow(`SELECT count(*) FROM artifact_message_refs WHERE message_id=?`, r.a.MessageID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("wrong-type consent wrote a reference: %d %v", count, err)
	}
	if err := pages.RecordArtifactRefs(t.Context(), r.f.receipt, r.a.MessageID, refs); err != nil {
		t.Fatal("ordinary Sheet fallback was refused", err)
	}
	var version int
	if err := r.f.rig.db.QueryRow(`SELECT consent_version FROM artifact_message_refs WHERE message_id=? AND page_id=?`, r.a.MessageID, id).Scan(&version); err != nil || version != 1 {
		t.Fatalf("ordinary Sheet consent changed: %d %v", version, err)
	}
}

func TestWordCraftMCPToolParamsAllowOnlyMeta(t *testing.T) {
	for _, tc := range []struct {
		params string
		name   string
		ok     bool
	}{
		{`{"name":"get_text"}`, "get_text", true},
		{`{"name":"get_text","arguments":{}}`, "get_text", true},
		{`{"name":"inspect_document","arguments":{},"_meta":{"claudecode/toolUseId":"t"}}`, "inspect_document", true},
		{`{"name":"get_text","arguments":{"doc":1},"_meta":{}}`, "", false},
		{`{"name":"get_text","_meta":{},"extra":true}`, "", false},
		{`{"name":"set_text","_meta":{}}`, "", false},
	} {
		name, ok := wordCraftMCPReadName(json.RawMessage(tc.params))
		if ok != tc.ok || (ok && name != tc.name) {
			t.Errorf("read %s: got %q %v", tc.params, name, ok)
		}
	}
	for _, tc := range []struct {
		params string
		ok     bool
	}{
		{`{"name":"append_text","arguments":{"text":"Hello","read_receipt":"r"}}`, true},
		{`{"name":"append_text","arguments":{"text":"Hello","read_receipt":"r"},"_meta":{"claudecode/toolUseId":"t"}}`, true},
		{`{"name":"append_text","arguments":{"text":"Hello"},"_meta":{}}`, false},
		{`{"name":"append_text","arguments":{"text":"Hello","read_receipt":"r","at":0},"_meta":{}}`, false},
		{`{"name":"append_text","arguments":{"text":"Hello","read_receipt":"r"},"extra":1}`, false},
		{`{"name":"append_text","_meta":{}}`, false},
	} {
		input, ok := wordCraftMCPAppendArgs(json.RawMessage(tc.params))
		if ok != tc.ok || (ok && (input.Text != "Hello" || input.ReadReceipt != "r")) {
			t.Errorf("append %s: got %+v %v", tc.params, input, ok)
		}
	}
}
