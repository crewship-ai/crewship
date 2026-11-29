//go:build real_wordcraft_engine

package api

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestWordCraftMCPAppendWithRealWASI(t *testing.T) {
	modulePath, pin := os.Getenv("WORDCRAFT_ENGINE_WASM"), os.Getenv("WORDCRAFT_ENGINE_WASM_SHA256")
	module, err := os.ReadFile(modulePath)
	if err != nil || len(pin) != 64 {
		t.Fatal("set the pinned WordCraft WASI test inputs")
	}
	start, err := os.ReadFile("../../lib/mooring/wordcraft-native-empty.json")
	if err != nil {
		t.Fatal(err)
	}
	r := newChatRunSheetRigWithWord(t, true, pin, start, true, "word-own")
	engine, err := craftengine.NewWASM("wordcraft", module, pin, craftengine.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	manager := craftsession.NewManager(craftsession.Config{
		Launch: craftsession.ExecLauncher("wordcraft", modulePath, pin, 1024), HostedWordcraft: true,
	})
	t.Cleanup(manager.Close)
	db, a := r.f.rig.db, r.a
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{ChainKey: []byte("synthetic-artifact-refs-chain"), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	r.f.pages.SetJournal(writer)
	storeConfig := mooring.NativeStoreConfig{Application: "wordcraft", EngineRevision: strings.Repeat("a", 40), EngineSHA256: pin, EditorBundle: strings.Repeat("c", 64)}
	storeConfig.Validate = (mooring.NativeCLIValidator{Application: "wordcraft", Engine: engine}).Validate
	r.m.documents.applications["wordcraft"] = craftNativeApplication{Store: storeConfig}
	r.m.config.WordCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	r.m.config.WordCraftMCPPilot = func(context.Context, string, string) bool { return true }
	writePilot := false
	r.m.config.WordCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return writePilot }

	token := internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, a.WorkspaceID, a.CrewID), a.WorkspaceID, a.AgentID, a.RunID)
	ctx := context.WithValue(context.WithValue(t.Context(), ctxInternalTokenWS, a.WorkspaceID), ctxInternalTokenCrew, a.CrewID)
	var session string
	rpc := func(method string, id int, params any) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/internal/craft-native/wordcraft-mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Mcp-Session-Id", session)
		w := httptest.NewRecorder()
		r.m.wordCraftMCP(w, req)
		if response := w.Header().Get("Mcp-Session-Id"); response != "" {
			session = response
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	initialized := rpc("initialize", 1, nil)
	if session == "" {
		t.Fatalf("missing hosted session: %s", initialized)
	}
	if catalog := rpc("tools/list", 2, nil); strings.Contains(catalog, wordCraftMCPAppendName) {
		t.Fatalf("write pilot bypass: %s", catalog)
	}
	writePilot = true
	if !strings.Contains(rpc("tools/list", 3, nil), wordCraftMCPAppendName) {
		t.Fatal("write pilot and explicit consent did not advertise append")
	}
	getText := map[string]any{"name": "get_text", "arguments": map[string]any{}}
	read := rpc("tools/call", 4, getText)
	const label = "WordCraft read_receipt for this document revision: "
	_, tail, ok := strings.Cut(read, label)
	readReceipt, _, _ := strings.Cut(tail, "\"")
	if !ok || readReceipt == "" {
		t.Fatalf("missing read receipt: %s", read)
	}
	const text = "Qualified append"
	args := map[string]any{"text": text, "read_receipt": readReceipt}
	edit := map[string]any{"name": wordCraftMCPAppendName, "arguments": args}
	appendResult := rpc("tools/call", 5, edit)
	if !strings.Contains(appendResult, `\"undoable\":true`) || strings.Contains(appendResult, text) {
		t.Fatalf("missing content-free commit receipt: %s", appendResult)
	}
	if again := rpc("tools/call", 5, edit); again != appendResult {
		t.Fatalf("exact replay changed the receipt: %s", again)
	}
	if stale := rpc("tools/call", 6, edit); !strings.Contains(stale, "stale_version") {
		t.Fatalf("reused a stale version: %s", stale)
	}
	if current := rpc("tools/call", 7, getText); strings.Count(current, text) != 1 {
		t.Fatalf("append not present exactly once: %s", current)
	}
	scope := mooring.EditLeaseScope{WorkspaceID: a.WorkspaceID, ArtifactID: "word-own"}
	commit, ok := latestWordCraftCommit(t.Context(), db, scope, a.HumanUserID, 1)
	if !ok || commit.Version != 2 || commit.BaseVersion != 1 || !commit.Undoable {
		t.Fatalf("missing persisted catch-up receipt: %+v", commit)
	}
	if _, ok := latestWordCraftCommit(t.Context(), db, scope, "other-user", 1); ok {
		t.Fatal("another human got the private commit metadata")
	}

	profile := CraftNativeDocumentProfile{
		Application: "wordcraft", EngineRevision: storeConfig.EngineRevision, CLISHA256: pin,
		EditorBundle: storeConfig.EditorBundle, EditorURL: "/_editor/b/" + storeConfig.EditorBundle + "/index.html", Engine: engine,
	}
	router, err := NewRouter(db, "wordcraft-mcp-test-secret-32-bytes", newTestLogger(),
		WithCraftNativeHTTP(CraftNativeHTTPConfig{Enabled: true, Profiles: map[string]CraftNativeDocumentProfile{"wordcraft": profile}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	bearer := mintIngressScopedToken(t, db, a.HumanUserID, "word-mcp-undo-owner", "pages:*")
	var admission, generation string
	human := func(method, path, query, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method,
			"/api/v1/pages/@word-own/craft/"+path+"?workspace_id="+a.WorkspaceID+query, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Craft-Session", admission)
		req.Header.Set("X-Craft-Generation", generation)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	open := human(http.MethodPost, "sessions", "", "{}")
	var admitted struct {
		Token string `json:"session_token"`
	}
	if open.Code != http.StatusCreated || json.Unmarshal(open.Body.Bytes(), &admitted) != nil || admitted.Token == "" {
		t.Fatalf("open human Word admission: %d %s", open.Code, open.Body)
	}
	admission = admitted.Token
	take := human(http.MethodPost, "lease", "", "{}")
	var lease struct {
		Generation string `json:"generation"`
	}
	if take.Code != http.StatusOK || json.Unmarshal(take.Body.Bytes(), &lease) != nil || lease.Generation == "" {
		t.Fatalf("take human Word lease: %d %s", take.Code, take.Body)
	}
	generation = lease.Generation
	packet, _ := json.Marshal(map[string]string{"operation_id": commit.ID})
	undo := human(http.MethodPost, "document/undo", "", string(packet))
	if undo.Code != http.StatusCreated || !strings.Contains(undo.Body.String(), `"version":"3"`) {
		t.Fatalf("undo Word: %d %s", undo.Code, undo.Body)
	}
	retry := human(http.MethodPost, "document/undo", "", string(packet))
	saved := human(http.MethodGet, "document/undo", "&operation_id="+commit.ID, "")
	if retry.Code != http.StatusOK || saved.Code != http.StatusOK || retry.Body.String() != undo.Body.String() || saved.Body.String() != undo.Body.String() {
		t.Fatalf("Undo receipts differ: new=%s retry=%d %s get=%d %s", undo.Body, retry.Code, retry.Body, saved.Code, saved.Body)
	}
	var head int64
	if err := db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id='word-own'`, a.WorkspaceID).Scan(&head); err != nil || head != 3 {
		t.Fatalf("undo version not committed exactly once: %d %v", head, err)
	}

	versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	key := artifacts.VersionKey{WorkspaceID: scope.WorkspaceID, PageID: scope.ArtifactID}
	owner := func(context.Context, *sql.Tx) (string, error) { return "user:" + a.HumanUserID, nil }
	agent := func(context.Context, *sql.Tx) (string, error) { return "agent:" + a.AgentID, nil }
	edited, err := versions.ReadVersion(t.Context(), key, 2, owner)
	if err != nil {
		t.Fatal(err)
	}
	laterCommit := commit
	laterCommit.BaseVersion, laterCommit.Version, laterCommit.ID = 3, 4, "synthetic-second-word-commit"
	record := func(ctx context.Context, tx *sql.Tx, receipt artifacts.VersionReceipt) error {
		body, err := json.Marshal(laterCommit)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO chat_sheet_apply_audits(id,chat_id,run_id,request_id,request_digest,state,receipt,application)
			VALUES(?,?,?,?,zeroblob(32),'saved',?,'wordcraft')`, laterCommit.ID, a.ChatID, a.RunID, laterCommit.ID, body); err != nil {
			return err
		}
		return recordCraftVersionOps(ctx, tx, craftVersionOps{
			WorkspaceID: scope.WorkspaceID, PageID: scope.ArtifactID, Version: receipt.Version, BaseVersion: 3,
			ActorKind: "agent", ActorID: a.AgentID, OperationID: laterCommit.ID, EnginePin: commit.EnginePin,
			RunID: a.RunID, ChatID: a.ChatID, Calculate: "saved",
		})
	}
	if _, err := versions.Apply(t.Context(), key, artifacts.VersionRequest{
		BaseVersion: 3, EntryPoint: edited.EntryPoint, Files: edited.Files, Record: record,
	}, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := versions.Apply(t.Context(), key, artifacts.VersionRequest{
		BaseVersion: 4, EntryPoint: "document.json",
		Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: start}},
	}, owner); err != nil {
		t.Fatal(err)
	}
	packet, _ = json.Marshal(map[string]string{"operation_id": laterCommit.ID})
	staleUndo := human(http.MethodPost, "document/undo", "", string(packet))
	if staleUndo.Code != http.StatusConflict || !strings.Contains(staleUndo.Body.String(), "stale_version") {
		t.Fatalf("first Undo after human save: %d %s", staleUndo.Code, staleUndo.Body)
	}
	live, err := versions.Read(t.Context(), key, owner)
	if err != nil || live.LatestVersion != 5 || !bytes.Equal(live.Manifest.Files["document.json"].Content, start) {
		t.Fatalf("stale Undo changed the human's version: %d %v", live.LatestVersion, err)
	}
	operations := human(http.MethodGet, "document/operations", "&from=3", "")
	if operations.Code != http.StatusOK || !strings.Contains(operations.Body.String(), laterCommit.ID) ||
		!strings.Contains(operations.Body.String(), "word_commit") {
		t.Fatalf("owner's Word catch-up: %d %s", operations.Code, operations.Body)
	}

	server := httptest.NewServer(router)
	defer server.Close()
	streamCtx, endStream := context.WithTimeout(t.Context(), 15*time.Second)
	defer endStream()
	stream, err := http.NewRequestWithContext(streamCtx, http.MethodGet,
		server.URL+"/api/v1/pages/@word-own/craft/events?workspace_id="+a.WorkspaceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	stream.Header.Set("Authorization", "Bearer "+bearer)
	stream.Header.Set("X-Craft-Session", admission)
	response, err := server.Client().Do(stream)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("open owner SSE: %v %v", response, err)
	}
	defer response.Body.Close()
	lines := bufio.NewScanner(response.Body)
	hasCommit := false
	for lines.Scan() {
		if strings.Contains(lines.Text(), laterCommit.ID) {
			hasCommit = true
			break
		}
	}
	if !hasCommit {
		t.Fatalf("authorized Word commit missing from stream: %v", lines.Err())
	}
	mustExec(t, db, `UPDATE pages SET owner_user_id=? WHERE workspace_id=? AND id='word-own'`, r.f.rig.adminID, a.WorkspaceID)
	retired := false
	for lines.Scan() {
		if strings.Contains(lines.Text(), laterCommit.ID) {
			t.Fatal("retired stream leaked a Word commit")
		}
		if lines.Text() == "event: session_retired" {
			retired = true
			break
		}
	}
	if !retired {
		t.Fatalf("Word stream stayed active after ownership changed: %v", lines.Err())
	}
	operations = human(http.MethodGet, "document/operations", "&from=3", "")
	if strings.Contains(operations.Body.String(), "word_commit") || strings.Contains(operations.Body.String(), laterCommit.ID) {
		t.Fatal("Word catch-up leaked a private receipt after ownership changed")
	}

}
