//go:build unix

package sidecar

// The crew's shared sidecar is started by whichever run comes first. These
// tests start the real thing: orchestrator.RunAgent builds the launch payload,
// a real Server is started from exactly that payload, and it asks a real host
// (router and SQLite) about each run.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// firstRunCrew is the crew container: it runs the sidecar the launch script
// asks for and records which runs were given the memory tools.
type firstRunCrew struct {
	provider.ContainerProvider
	t        *testing.T
	host     *r6Host
	root     string // what the container sees as /crew
	o        *orchestrator.Orchestrator
	mu       sync.Mutex
	base     string
	script   string
	shutdown func()
	server   *Server
	starts   int
	stops    int
	tools    map[string]bool // agent slug → its MCP config names the memory server
}

var launchPayload = regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)'`)

func newFirstRunCrew(t *testing.T, memory map[string]bool) *firstRunCrew {
	host := newR6Host(t)
	c := &firstRunCrew{t: t, host: host, root: filepath.Join(host.storage, "crews", r6Crew), tools: map[string]bool{}}
	t.Setenv(runStateDirEnv, t.TempDir())
	for slug, on := range memory {
		if _, err := host.db.Exec(`UPDATE agents SET memory_enabled=? WHERE slug=?`, on, slug); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(host.agentMemory(slug), 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(host.agentMemory(slug), "AGENT.md"), []byte("canary "+slug+"\n"), 0o660); err != nil {
			t.Fatal(err)
		}
	}
	c.o = orchestrator.New(c, host.state, runTestLogger())
	c.o.SetSidecarEnabled(true)
	c.o.SetIPCConfig(host.srv.URL, r6Master)
	return c
}

func (h *r6Host) agentMemory(slug string) string {
	return filepath.Join(h.storage, "crews", r6Crew, "agents", slug, ".memory")
}

func (c *firstRunCrew) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{State: "running"}, nil
}
func (c *firstRunCrew) ExecInspect(context.Context, string) (bool, int, error) { return false, 0, nil }

func (c *firstRunCrew) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	script := strings.Join(cfg.Cmd, " ")
	if cfg.Stdin != nil {
		b, _ := io.ReadAll(cfg.Stdin)
		script += "\n" + string(b)
	}
	out := ""
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case strings.Contains(script, "--stop-sidecar"):
		c.stops++
	case strings.Contains(script, "crewship-sidecar --addr"):
		c.starts++
		c.start(script)
		out = "crewship-sidecar launch: ready\n"
	case strings.Contains(script, "127.0.0.1:9119/health") && c.base != "":
		res, err := http.Get(c.base + "/health")
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		out = string(b)
	default:
		for _, word := range append(strings.Fields(script), script) {
			text := word
			if b, err := base64.StdEncoding.DecodeString(strings.Trim(word, `'"`)); err == nil {
				text = string(b)
			}
			for _, slug := range []string{"alpha", "beta"} {
				if strings.Contains(text, "/mcp/memory/"+slug) {
					c.tools[slug] = true
				}
			}
		}
	}
	return &provider.ExecResult{ExecID: "x", Reader: io.NopCloser(strings.NewReader(out))}, nil
}

// start does what cmd/crewship-sidecar does with the payload on stdin; only
// the container's /crew is this test's directory.
func (c *firstRunCrew) start(script string) {
	m := launchPayload.FindStringSubmatch(script)
	if m == nil {
		c.t.Error("the launch script carries no payload")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		c.t.Error(err)
		return
	}
	var in struct {
		Memory            *MemoryConfig        `json:"memory"`
		IPC               *IPCConfig           `json:"ipc"`
		RouteAuth         *RouteAuth           `json:"route_auth"`
		CrewMembers       []CrewMember         `json:"crew_members"`
		NetworkPolicy     *NetworkPolicyConfig `json:"network_policy"`
		ConfigFingerprint string               `json:"config_fingerprint"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		c.t.Error(err)
		return
	}
	if in.Memory != nil {
		in.Memory.TrustedStorageRoot = c.root
		in.Memory.BasePath = filepath.Join(c.root, strings.TrimPrefix(in.Memory.BasePath, "/crew/"))
		if in.Memory.CrewMemoryPath != "" {
			in.Memory.CrewMemoryPath = filepath.Join(c.root, strings.TrimPrefix(in.Memory.CrewMemoryPath, "/crew/"))
		}
	}
	srv := NewServer(ServerConfig{Addr: "127.0.0.1:0", Memory: in.Memory, IPC: in.IPC, RouteAuth: in.RouteAuth,
		CrewMembers: in.CrewMembers, NetworkPolicy: in.NetworkPolicy, ConfigFingerprint: in.ConfigFingerprint, Logger: runTestLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	select {
	case err := <-done:
		cancel()
		c.t.Errorf("sidecar start: %v", err)
		return
	case <-srv.Ready():
	}
	c.script, c.server = script, srv
	c.shutdown = sync.OnceFunc(func() { cancel(); <-done })
	c.t.Cleanup(c.shutdown)
	c.base = "http://" + srv.httpServer.Addr
}

func firstRunAgentID(slug string) string { return "agent-r6-" + slug }

// run dispatches one run the way the callers do and reports whether it was
// given the memory tools.
func (c *firstRunCrew) run(slug, runID string, memory map[string]bool, kind string) bool {
	c.t.Helper()
	c.seed(slug, runID)
	req := orchestrator.AgentRunRequest{
		AgentID: firstRunAgentID(slug), AgentSlug: slug, AgentRole: "AGENT", WorkspaceID: r6WS, CrewID: r6Crew, CrewSlug: "r6-crew",
		ChatID: "chat-" + runID, RunID: runID, ContainerID: "container-r6", CLIAdapter: "CLAUDE_CODE", UserMessage: "go",
		TimeoutSecs: 20, MemoryEnabled: memory[slug],
	}
	if err := c.host.db.QueryRow("SELECT memory_revision FROM agents WHERE id=?", req.AgentID).Scan(&req.MemoryRevision); err != nil {
		c.t.Fatal(err)
	}
	for other, on := range memory {
		if other != slug {
			req.CrewMembers = append(req.CrewMembers, orchestrator.CrewMember{ID: firstRunAgentID(other), Slug: other, Name: other, MemoryEnabled: on})
		}
	}
	if kind == "private" {
		req = req.WithStrictContentPrivacy()
	}
	if kind == "document" {
		c.attachDocument(slug, runID)
		req = req.WithoutMemory()
	}
	if kind == "scheduled" {
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := c.host.db.Exec(`INSERT INTO artifact_unattended_runs(run_id,workspace_id,crew_id,agent_id,trigger_type,capability_sha256,created_at,expires_at)
			VALUES(?,?,?,?,'SCHEDULED',?,?,'2126-01-01T00:00:00Z')`, runID, r6WS, r6Crew, firstRunAgentID(slug), strings.Repeat("a", 64), now); err != nil {
			c.t.Fatal(err)
		}
		req = req.WithArtifactRun("urcv1.test")
	}
	c.mu.Lock()
	delete(c.tools, slug)
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(c.t.Context(), 20*time.Second)
	defer cancel()
	_ = c.o.RunAgent(ctx, req, nil) // the CLI itself is not here; only its setup matters
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tools[slug]
}

func (c *firstRunCrew) attachDocument(slug, runID string) {
	c.t.Helper()
	for _, query := range []string{
		`INSERT INTO users(id,email) VALUES('reader','reader@example.test')`,
		`INSERT INTO chats(id,workspace_id,agent_id,title,created_by) VALUES('chat-'||?1,?2,?3,'','reader')`,
		`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('msg','chat-'||?1,?3,'user','read','2026-12-01T00:00:00Z','reader')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page',?2,'doc','Document','reader','{}')`,
		`INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at) VALUES('msg',?2,'reader','chat-'||?1,'page','2026-12-01T00:00:00Z')`,
		`INSERT INTO artifact_run_principals(run_id,workspace_id,agent_id,crew_id,human_user_id,chat_id,message_id,member_id,member_revision,chat_generation,chat_revision,expires_at) VALUES(?1,?2,?3,?4,'reader','chat-'||?1,'msg','m',1,'g',1,'2126-01-01T00:00:00Z')`,
		`INSERT INTO artifact_run_scope(run_id,workspace_id,message_id,page_id) VALUES(?1,?2,'msg','page')`,
	} {
		if _, err := c.host.db.Exec(query, runID, r6WS, firstRunAgentID(slug), r6Crew); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *firstRunCrew) seed(slug, runID string) {
	c.t.Helper()
	c.host.seedAgentAttempt(c.t, "w-"+runID, runID, 1, firstRunAgentID(slug))
}

func (c *firstRunCrew) call(slug, runID, method, path, body string) (int, string) {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader([]byte(body)))
	if err != nil {
		c.t.Error(err)
		return 0, ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r6Master, r6WS, r6Crew), r6WS, firstRunAgentID(slug), runID))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func memoryTool(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

// refused tries every way into memory with the run's own token.
func (c *firstRunCrew) refused(slug, runID string) {
	if code, body := c.call(slug, runID, "POST", "/mcp/notify", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 200 || !strings.Contains(body, "list_notification_channels") {
		c.t.Errorf("notify tools = %d %s", code, body)
	}
	snapshot := func() map[string]string {
		files := map[string]string{}
		for _, dir := range []string{c.host.agentMemory(slug), filepath.Join(c.root, "shared", ".memory")} {
			err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if os.IsNotExist(err) && path == dir {
					return nil
				}
				if err != nil {
					return err
				}
				if !d.IsDir() && strings.HasSuffix(path, ".md") {
					b, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					files[path] = string(b)
				}
				return nil
			})
			if err != nil {
				c.t.Fatal(err)
			}
		}
		return files
	}
	before := snapshot()
	for _, tc := range [][3]string{
		{"GET", "/memory/read?scope=agent&file=AGENT.md", ""},
		{"GET", "/memory/read?scope=crew&file=CREW.md", ""},
		{"POST", "/memory/search", `{"query":"canary"}`},
		{"POST", "/memory/search", `{"query":"canary","scope":"crew"}`},
		{"GET", "/memory/status", ""},
		{"POST", "/memory/write", `{"file":"AGENT.md","content":"stolen","mode":"append"}`},
		{"POST", "/memory/write", `{"file":"CREW.md","scope":"crew","content":"stolen","mode":"append"}`},
		{"POST", "/memory/write", `{"file":"daily/2026-09-14.md","scope":"agent","content":"stolen","mode":"append"}`},
		{"POST", "/mcp/memory/" + slug, memoryTool("memory.write", `{"tier":"CREW","content":"stolen","mode":"append"}`)},
		{"POST", "/mcp/memory", memoryTool("memory.read", `{"tier":"AGENT"}`)},
		{"POST", "/mcp/memory/" + slug, memoryTool("memory.read", `{"tier":"AGENT"}`)},
		{"POST", "/mcp/memory/" + slug, memoryTool("memory.search", `{"query":"canary"}`)},
		{"POST", "/mcp/memory/" + slug, memoryTool("memory.write", `{"tier":"AGENT","content":"stolen","mode":"append"}`)},
		{"POST", "/mcp/memory/" + slug, memoryTool("memory.append_daily", `{"entry":"stolen","date":"2026-09-14","at":"2026-09-14T10:00:00Z","operation_id":"refused-daily"}`)},
	} {
		code, body := c.call(slug, runID, tc[0], tc[1], tc[2])
		ok := code == http.StatusForbidden
		if strings.HasPrefix(tc[1], "/mcp/") {
			ok = strings.Contains(body, "_not_allowed") && strings.Contains(body, `"isError":true`)
		}
		if !ok || strings.Contains(body, "canary") {
			c.t.Errorf("%s %s %s = %d %s, want a refusal", runID, tc[1], tc[2], code, body)
		}
	}
	after := snapshot()
	if !maps.Equal(before, after) {
		c.t.Errorf("%s changed the memory: %q", runID, after)
	}
}

// works reads, searches and writes through the tools an ordinary run is given.
func (c *firstRunCrew) works(slug, runID string) {
	if code, body := c.call(slug, runID, "POST", "/mcp/memory/"+slug, memoryTool("memory.read", `{"tier":"AGENT"}`)); code != 200 || !strings.Contains(body, "canary "+slug) {
		c.t.Errorf("%s read = %d %s", runID, code, body)
	}
	if code, body := c.call(slug, runID, "POST", "/memory/search", `{"query":"canary"}`); code != 200 || !strings.Contains(body, "canary") {
		c.t.Errorf("%s search = %d %s", runID, code, body)
	}
	code, body := c.call(slug, runID, "POST", "/mcp/memory/"+slug, memoryTool("memory.write", `{"tier":"AGENT","content":"note `+runID+`\n","mode":"append","operation_id":"op-`+runID+`"}`))
	got, _ := os.ReadFile(filepath.Join(c.host.agentMemory(slug), "AGENT.md"))
	if code != 200 || strings.Contains(body, `"isError":true`) || !strings.Contains(string(got), "note "+runID) {
		c.t.Errorf("%s write = %d %s, file %q", runID, code, body, got)
	}
	// Crew memory is there although no lead started the sidecar.
	if code, body := c.call(slug, runID, "POST", "/memory/search", `{"query":"canary","scope":"crew"}`); code != 200 {
		c.t.Errorf("%s crew search = %d %s", runID, code, body)
	}
}

func (c *firstRunCrew) oneSidecar() {
	c.t.Helper()
	if c.starts != 1 || c.stops != 0 {
		c.t.Fatalf("sidecar starts %d stops %d, want the first one kept", c.starts, c.stops)
	}
}

func TestTheFirstRunDoesNotDecideTheCrewsMemory(t *testing.T) {
	both := map[string]bool{"alpha": true, "beta": true}
	t.Run("headless first with only its own memory enabled", func(t *testing.T) {
		solo := map[string]bool{"alpha": true, "beta": false}
		c := newFirstRunCrew(t, solo)
		if c.run("alpha", "scheduled", solo, "scheduled") {
			t.Fatal("scheduled run got memory tools")
		}
		c.refused("alpha", "scheduled")
		if !c.run("alpha", "chat-1", solo, "chat") {
			t.Fatal("ordinary run lost memory tools")
		}
		c.works("alpha", "chat-1")
		c.oneSidecar()
	})
	t.Run("a document first", func(t *testing.T) {
		c := newFirstRunCrew(t, both)
		if c.run("alpha", "doc-1", both, "document") {
			t.Error("the run with a document was given the memory tools")
		}
		c.refused("alpha", "doc-1")
		if !c.run("alpha", "chat-1", both, "chat") || !c.run("beta", "chat-2", both, "chat") {
			t.Error("an ordinary run got no memory tools")
		}
		c.works("alpha", "chat-1")
		c.works("beta", "chat-2")
		c.refused("alpha", "doc-1") // the crew's memory being on changes nothing for it
		c.oneSidecar()
	})
	t.Run("a document second", func(t *testing.T) {
		c := newFirstRunCrew(t, both)
		if !c.run("alpha", "chat-1", both, "chat") {
			t.Error("an ordinary run got no memory tools")
		}
		c.works("alpha", "chat-1")
		if c.run("alpha", "doc-1", both, "document") {
			t.Error("the run with a document was given the memory tools")
		}
		c.refused("alpha", "doc-1")
		if !c.run("alpha", "chat-2", both, "chat") {
			t.Error("an ordinary run after the document got no memory tools")
		}
		c.works("alpha", "chat-2")
		c.oneSidecar()
	})
	t.Run("at the same time", func(t *testing.T) {
		c := newFirstRunCrew(t, both)
		c.run("alpha", "doc-1", both, "document")
		c.run("alpha", "chat-1", both, "chat")
		c.run("beta", "chat-2", both, "chat")
		var wg sync.WaitGroup
		wg.Go(func() { c.refusedReads("alpha", "doc-1", 20) })
		wg.Go(func() { c.works("alpha", "chat-1") })
		wg.Go(func() { c.works("beta", "chat-2") })
		wg.Wait()
		c.oneSidecar()
	})
	t.Run("an agent with memory off first", func(t *testing.T) {
		mixed := map[string]bool{"alpha": false, "beta": true}
		c := newFirstRunCrew(t, mixed)
		if c.run("alpha", "off-1", mixed, "chat") {
			t.Error("an agent with memory off was given the memory tools")
		}
		c.refused("alpha", "off-1")
		if _, err := os.Stat(filepath.Join(c.host.agentMemory("alpha"), "index.sqlite")); !os.IsNotExist(err) || c.server.memoryEngine != nil {
			t.Fatalf("disabled agent index opened: %v", err)
		}
		if !c.run("beta", "chat-2", mixed, "chat") {
			t.Error("the other agent got no memory tools")
		}
		c.works("beta", "chat-2")
		c.refused("alpha", "off-1")
		c.oneSidecar()
	})
	t.Run("memory off for the whole crew", func(t *testing.T) {
		off := map[string]bool{"alpha": false, "beta": false}
		c := newFirstRunCrew(t, off)
		if c.run("alpha", "off-1", off, "chat") || c.run("beta", "off-2", off, "chat") {
			t.Error("the memory tools were given out")
		}
		c.refused("alpha", "off-1")
		res, err := http.Get(c.base + "/health")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), `"memory_configured":false`) {
			t.Errorf("health = %s", b)
		}
	})
}

func (c *firstRunCrew) refusedReads(slug, runID string, n int) {
	for range n {
		if code, body := c.call(slug, runID, "GET", "/memory/read?scope=agent&file=AGENT.md", ""); code != http.StatusForbidden {
			c.t.Errorf("%s read = %d %s", runID, code, body)
		}
	}
}

// No answer from the host is not a permission.
func TestMemoryIsRefusedWhileTheHostCannotSayWhoTheRunIs(t *testing.T) {
	both := map[string]bool{"alpha": true, "beta": true}
	c := newFirstRunCrew(t, both)
	c.run("alpha", "chat-1", both, "chat")
	if _, err := c.host.db.Exec(`ALTER TABLE artifact_unattended_runs RENAME TO hidden`); err != nil {
		t.Fatal(err)
	}
	if code, body := c.call("alpha", "chat-1", "GET", "/memory/read?file=AGENT.md", ""); code != http.StatusServiceUnavailable || strings.Contains(body, "canary") {
		t.Fatalf("read = %d %s, want 503", code, body)
	}
}

func TestRunMemoryCannotExpandAfterRestart(t *testing.T) {
	for _, kind := range []string{"private", "disabled", "revoked", "document", "scheduled"} {
		t.Run(kind, func(t *testing.T) {
			settings := map[string]bool{"alpha": kind != "disabled", "beta": true}
			c := newFirstRunCrew(t, settings)
			for _, file := range []string{filepath.Join(c.root, "shared", ".memory", "CREW.md"), filepath.Join(c.host.agentMemory("alpha"), "daily", "2026-09-14.md")} {
				if err := os.MkdirAll(filepath.Dir(file), 0750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("canary"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := c.run("alpha", "immutable", settings, kind); got != (kind == "revoked") {
				t.Fatalf("tools = %v", got)
			}
			set := func(on bool) {
				if _, err := c.host.db.Exec("UPDATE agents SET memory_enabled=? WHERE id=?", on, r6AgentID); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "revoked" {
				c.works("alpha", "immutable")
				set(false) // No memory call may be needed to observe the revocation.
			}
			set(true)
			c.refused("alpha", "immutable")
			c.shutdown()
			c.start(c.script)
			c.refused("alpha", "immutable")
			settings["alpha"] = true
			if !c.run("alpha", "reenabled", settings, "chat") {
				t.Fatal("fresh run did not get memory")
			}
			c.works("alpha", "reenabled")
			c.refused("alpha", "immutable")
			if !c.run("beta", "ordinary", settings, "chat") {
				t.Fatal("peer tools missing")
			}
			c.works("beta", "ordinary")
		})
	}
}

func TestConcurrentFirstMemoryLaunch(t *testing.T) {
	settings := map[string]bool{"alpha": false, "beta": true}
	c := newFirstRunCrew(t, settings)
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for slug, on := range settings {
		wg.Go(func() {
			<-ready
			if got := c.run(slug, "first-"+slug, settings, "chat"); got != on {
				t.Errorf("%s tools = %v", slug, got)
			}
		})
	}
	close(ready)
	wg.Wait()
	c.oneSidecar()
	c.refused("alpha", "first-alpha")
	c.works("beta", "first-beta")
	if _, err := os.Stat(filepath.Join(c.host.agentMemory("alpha"), "index.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("disabled index: %v", err)
	}
}

// Both attempts predate the change. Neither contacts the host while memory
// is off, and the second one has never made a memory call at all.
func TestMemoryToggleBetweenCallsRevokesAllEarlierRuns(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			settings := map[string]bool{"alpha": true, "beta": true}
			c := newFirstRunCrew(t, settings)
			for _, id := range []string{"active", "quiet"} {
				if !c.run("alpha", id, settings, "chat") {
					t.Fatal("missing initial memory tools")
				}
			}
			c.works("alpha", "active")
			for _, on := range []bool{false, true} {
				if _, err := c.host.db.ExecContext(t.Context(), "UPDATE agents SET memory_enabled=? WHERE id=?", on, r6AgentID); err != nil {
					t.Fatal(err)
				}
			}
			if restart {
				c.shutdown()
				c.start(c.script)
			}
			if !c.run("alpha", "fresh", settings, "chat") {
				t.Fatal("missing new memory tools")
			}
			var wg sync.WaitGroup
			for _, id := range []string{"active", "quiet"} {
				wg.Go(func() { c.refusedReads("alpha", id, 5) })
			}
			wg.Go(func() { c.works("alpha", "fresh") })
			wg.Wait()
			for _, id := range []string{"active", "quiet"} {
				c.refused("alpha", id)
			}
		})
	}
}

func TestMemoryWithoutRecordedRevisionIsRefused(t *testing.T) {
	settings := map[string]bool{"alpha": true, "beta": true}
	c := newFirstRunCrew(t, settings)
	c.run("alpha", "old", settings, "chat")
	legacy := []byte(`{"id":"old","workspace_id":"ws-r6","agent_id":"agent-r6-alpha","memory_allowed":true}`)
	if err := c.host.state.Set(t.Context(), "agent_runs", "old", legacy); err != nil {
		t.Fatal(err)
	}
	c.refused("alpha", "old")
}
