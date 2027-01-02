package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
)

const fakeGridCraftBuildEnv = "CREWSHIP_TEST_GRIDCRAFT_BUILD"

// fakeGridCraftEngine is the hosted engine's protocol without the engine: the
// test binary runs it as the worker process. A read answers with the SHA-256
// of the workbook the worker was opened on.
func fakeGridCraftEngine(build string) {
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(line, &req) != nil {
			return
		}
		var result any = struct{}{}
		switch req.Method {
		case "crewship.info":
			result = map[string]string{"profile": craftsession.HostedGridcraftProfile}
		case "crewship.catalog":
			schema := map[string]any{"type": "object", "properties": map[string]any{"range": map[string]string{"type": "string"}}}
			result = map[string]any{"instructions": "Instructions of build " + build + ".",
				"resources": []map[string]string{{"uri": "gridcraft://workbook", "name": "workbook"}, {"uri": "file:///etc", "name": "other"}},
				"tools": []map[string]any{{"name": "read_range", "inputSchema": schema}, {"name": "write_range", "inputSchema": schema},
					{"name": "open_workbook", "inputSchema": schema}}}
		case "crewship.read":
			text, _ := json.Marshal(map[string]any{"sheet": "L", "range": "B8", "values": [][]string{{fakeWorkbookSum(".")}}})
			result = map[string]any{"ok": true, "result": map[string]any{"isError": false, "content": []map[string]string{{"type": "text", "text": string(text)}}}}
		}
		answer, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		_, _ = os.Stdout.Write(append(answer, '\n'))
	}
}

func fakeWorkbookSum(dir string) string {
	names, _ := filepath.Glob(filepath.Join(dir, "doc.xls*"))
	if len(names) != 1 {
		return "no workbook"
	}
	raw, _ := os.ReadFile(names[0])
	return contentSum(raw)
}

func contentSum(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// slowGridCraft is an engine whose start waits for the test.
type slowGridCraft struct {
	manager *craftsession.Manager
	mu      sync.Mutex
	gate    chan struct{}
	broken  bool
	opened  []string // workbooks the engine was started on
}

func newSlowGridCraft(t *testing.T, build string) *slowGridCraft {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	g := &slowGridCraft{gate: make(chan struct{})}
	g.manager = craftsession.NewManager(craftsession.Config{HostedGridcraft: true, WorkerBudget: &craftsession.WorkerBudget{}, TempRoot: t.TempDir(),
		Launch: func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			g.mu.Lock()
			g.opened = append(g.opened, fakeWorkbookSum(dir))
			gate, broken := g.gate, g.broken
			g.mu.Unlock()
			if broken {
				return nil, errors.New("engine does not start")
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return craftengine.StartWorker(craftengine.WorkerSpec{Exe: exe, Env: []string{fakeGridCraftBuildEnv + "=" + build}, Application: "gridcraft",
				ModulePath: "/nonexistent", SHA256: strings.Repeat("0", 64), Dir: dir, EngineArgs: args, RPCOnly: true})
		}})
	t.Cleanup(g.manager.Close)
	return g
}

func (g *slowGridCraft) release() { close(g.gate) }
func (g *slowGridCraft) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gate = make(chan struct{})
}
func (g *slowGridCraft) fail(broken bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.broken = broken
}
func (g *slowGridCraft) opens() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.opened...)
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

type toolListRig struct {
	*sitScenario
	engine  *slowGridCraft
	url     string
	session string
}

func newToolListRig(t *testing.T) *toolListRig {
	t.Helper()
	wait, first := gridCraftCatalogWait, gridCraftCatalogRetryFirst
	gridCraftCatalogWait, gridCraftCatalogRetryFirst = 200*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { gridCraftCatalogWait, gridCraftCatalogRetryFirst = wait, first })
	r := &toolListRig{sitScenario: newSheetITScenario(t), engine: newSlowGridCraft(t, "one")}
	t.Cleanup(r.m.gridCraftLists.close)
	engine := r.engine
	r.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return engine.manager }
	r.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	const path = "/api/v1/internal/craft-native/gridcraft-mcp"
	r.host.Config.Handler.(*Router).mux.Handle("POST "+path, r.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(r.m.gridCraftMCP))))
	r.url = r.host.URL + path
	r.send("Read the attached workbook", true)
	return r
}

func (r *toolListRig) post(method string, params any) (string, http.Header, error) {
	a, master := r.f.a, r.f.pages.artifactMasterToken
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	key := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID))
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(key, a.WorkspaceID, a.AgentID, r.resolver.runID))
	req.Header.Set("Mcp-Session-Id", r.session)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return string(raw), res.Header, err
}

// list asks for a list and fails when the answer took longer than an MCP client allows.
func (r *toolListRig) list(method string) string {
	r.t.Helper()
	started := time.Now()
	answer, _, err := r.post(method, struct{}{})
	if err != nil {
		r.t.Fatalf("%s: %v", method, err)
	}
	if took := time.Since(started); took > 10*time.Second {
		r.t.Fatalf("%s took %s", method, took)
	}
	return answer
}

func (r *toolListRig) readCell() chan string {
	answer := make(chan string, 1)
	go func() {
		text, _, err := r.post("tools/call", map[string]any{"name": "read_range", "arguments": map[string]any{"range": "L!B8"}})
		if err != nil {
			text = "request failed: " + err.Error()
		}
		answer <- text
	}()
	return answer
}

func (r *toolListRig) receive(answer chan string) string {
	r.t.Helper()
	select {
	case text := <-answer:
		return text
	case <-time.After(30 * time.Second):
		r.t.Fatal("the read never answered")
		return ""
	}
}

func (r *toolListRig) ready() {
	r.t.Helper()
	eventually(r.t, "the tool list was never read", func() bool {
		return strings.Contains(r.list("tools/list"), `"read_range"`)
	})
}

func TestGridCraftListsDoNotWaitForASlowEngine(t *testing.T) {
	r := newToolListRig(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	r.m.preloadGridCraftTools()
	eventually(t, "the list is not read ahead of the first request", func() bool { return len(r.engine.opens()) == 1 })

	// The engine has not started yet: a quick answer that says so.
	for _, method := range []string{"initialize", "tools/list", "resources/list"} {
		if got := r.list(method); !strings.Contains(got, "engine_starting") || !strings.Contains(got, "Try again") {
			t.Fatalf("%s before the engine started: %s", method, got)
		}
	}
	r.engine.release()
	r.ready()

	// The engine is slow again, now over the person's workbook. The lists do
	// not need it; the first read waits for it and returns that workbook.
	r.engine.hold()
	read := r.readCell()
	eventually(t, "the read did not open the workbook", func() bool { return len(r.engine.opens()) == 2 })
	if got := r.list("initialize"); !strings.Contains(got, "Instructions of build one.") || !strings.Contains(got, `"protocolVersion"`) {
		t.Fatalf("initialize while the engine is slow: %s", got)
	}
	if got := r.list("tools/list"); !strings.Contains(got, `"read_range"`) || strings.Contains(got, "open_workbook") {
		t.Fatalf("tools/list while the engine is slow: %s", got)
	}
	if got := r.list("resources/list"); !strings.Contains(got, "gridcraft://workbook") || strings.Contains(got, "file:///etc") {
		t.Fatalf("resources/list while the engine is slow: %s", got)
	}
	select {
	case got := <-read:
		t.Fatalf("the read answered without the engine: %s", got)
	default:
	}
	r.engine.release()
	if got := r.receive(read); !strings.Contains(got, contentSum(r.v1)) || strings.Contains(got, `"isError":true`) {
		t.Fatalf("the first read: %s", got)
	}
	// Only the read opened the person's workbook; the lists came from the empty one.
	if opens := r.engine.opens(); len(opens) != 2 || opens[0] != contentSum(blank) || opens[1] != contentSum(r.v1) {
		t.Fatalf("workbooks opened: %v", opens)
	}
}

func TestGridCraftFirstReadWaitsForTheListInProgress(t *testing.T) {
	r := newToolListRig(t)
	r.m.preloadGridCraftTools()
	eventually(t, "the list is not read ahead", func() bool { return len(r.engine.opens()) == 1 })
	read := r.readCell()
	select {
	case got := <-read:
		t.Fatalf("the read was turned away: %s", got)
	case <-time.After(300 * time.Millisecond):
	}
	r.engine.release()
	if got := r.receive(read); !strings.Contains(got, contentSum(r.v1)) {
		t.Fatalf("the first read: %s", got)
	}
}

func TestGridCraftBrokenEngineIsReportedAndRetried(t *testing.T) {
	r := newToolListRig(t)
	r.engine.fail(true)
	r.engine.release()
	r.m.preloadGridCraftTools()
	eventually(t, "a broken engine is not reported", func() bool {
		return strings.Contains(r.list("tools/list"), `"message":"`+CraftSheetReasonEngineFailed+`"`)
	})
	if got := r.receive(r.readCell()); !strings.Contains(got, CraftSheetReasonEngineFailed) || !strings.Contains(got, `"isError":true`) {
		t.Fatalf("a read of a broken engine: %s", got)
	}
	r.engine.fail(false)
	r.ready()
	// A list once read outlives a later failure; a read still says what is wrong.
	r.engine.fail(true)
	if got := r.receive(r.readCell()); !strings.Contains(got, CraftSheetReasonEngineFailed) {
		t.Fatalf("a read of an engine broken later: %s", got)
	}
	r.ready()
}

func TestGridCraftReplacedEngineNeverAnswersWithTheOldList(t *testing.T) {
	r := newToolListRig(t)
	r.m.preloadGridCraftTools()
	eventually(t, "the list is not read ahead", func() bool { return len(r.engine.opens()) == 1 })
	r.m.gridCraftLists.mu.Lock()
	old := r.m.gridCraftLists.current
	r.m.gridCraftLists.mu.Unlock()

	replace := func(engine *slowGridCraft, sha string) {
		d := r.m.documents
		d.mu.Lock()
		defer d.mu.Unlock()
		app := d.applications[craftapps.Sheet]
		app.Store.EngineSHA256 = strings.Repeat(sha, 64)
		d.applications[craftapps.Sheet] = app
		d.profiles[craftapps.Sheet] = CraftNativeDocumentProfile{Application: craftapps.Sheet, CLISHA256: strings.Repeat(sha, 64)}
		r.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return engine.manager }
	}
	two := newSlowGridCraft(t, "two")
	two.release()
	replace(two, "d")
	r.m.preloadGridCraftTools()
	r.engine.release() // the old engine's list arrives late
	r.m.gridCraftLists.mu.Lock()
	current := r.m.gridCraftLists.current
	r.m.gridCraftLists.mu.Unlock()
	if current == old {
		t.Fatal("the old engine's entry was kept")
	}
	catalog, reason := r.m.gridCraftLists.wait(t.Context(), current, 20*time.Second)
	if reason != "" || catalog.Instructions != "Instructions of build two." {
		t.Fatalf("list after the replacement: %+v %q", catalog, reason)
	}

	// The next engine is slow: no list yet is right, the previous one is not.
	three := newSlowGridCraft(t, "three")
	replace(three, "e")
	r.m.preloadGridCraftTools()
	if got, _ := r.m.gridCraftLists.wait(t.Context(), r.m.gridCraftLists.current, 50*time.Millisecond); got != nil {
		t.Fatalf("a slow new engine answered with %q", got.Instructions)
	}
	three.release()
	catalog, reason = r.m.gridCraftLists.wait(t.Context(), r.m.gridCraftLists.current, 20*time.Second)
	if reason != "" || catalog.Instructions != "Instructions of build three." {
		t.Fatalf("list of the third engine: %+v %q", catalog, reason)
	}
}

func TestGridCraftListsAreAuthorizedAndCutOnEveryRequest(t *testing.T) {
	r := newToolListRig(t)
	r.engine.release()
	r.m.preloadGridCraftTools()
	r.ready()
	if got := r.list("tools/list"); strings.Contains(got, `"write_range"`) {
		t.Fatalf("a read-only run was offered a write: %s", got)
	}

	// The same remembered list, for a run that may write.
	r.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
	answer, header, err := r.post("initialize", struct{}{})
	if r.session = header.Get("Mcp-Session-Id"); err != nil || r.session == "" || !strings.Contains(answer, "read_receipt") {
		t.Fatalf("initialize of a run that may write: %s %v", answer, err)
	}
	if got := r.list("tools/list"); !strings.Contains(got, `"write_range"`) || !strings.Contains(got, `"read_receipt"`) {
		t.Fatalf("a run that may write: %s", got)
	}
	r.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return false }
	if got := r.list("tools/list"); strings.Contains(got, `"write_range"`) || strings.Contains(got, "read_receipt") || !strings.Contains(got, `"read_range"`) {
		t.Fatalf("after writing was withdrawn: %s", got)
	}

	pilot := r.m.config.GridCraftMCPPilot
	r.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return false }
	if got := r.list("tools/list"); !strings.Contains(got, CraftSheetReasonFeatureOff) || strings.Contains(got, "read_range") {
		t.Fatalf("with GridCraft tools off: %s", got)
	}
	r.m.config.GridCraftMCPPilot = pilot
	mustExec(t, r.f.rig.db, `UPDATE feature_flag_overrides SET enabled=0 WHERE id='sit-flag-on'`)
	for _, method := range []string{"initialize", "tools/list", "resources/list"} {
		if got := r.list(method); !strings.Contains(got, `"error"`) || strings.Contains(got, "read_range") || strings.Contains(got, "Instructions of build") {
			t.Fatalf("%s after the run lost the document: %s", method, got)
		}
	}
}
