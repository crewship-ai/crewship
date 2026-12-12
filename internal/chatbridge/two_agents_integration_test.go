//go:build integration && linux

package chatbridge

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/docker"
)

// Keep setup and credential staging synthetic. Only the agent invocation
// crosses the sandbox boundary, with a fixed script and synthetic arguments.
type mailboxSandboxes struct {
	*recordingContainer
	runtime provider.SandboxRuntime
	refs    map[string]provider.SandboxRef
	conv    *conversation.Store
}

func (c *mailboxSandboxes) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if !execHasHome(cfg.Env) || cfg.Stdin != nil {
		return c.recordingContainer.Exec(ctx, cfg)
	}
	var agent, chat string
	for _, kv := range cfg.Env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "CREWSHIP_AGENT_ID":
			agent = v
		case "CREWSHIP_CHAT_ID":
			chat = v
		}
	}
	ref, ok := c.refs[agent]
	if !ok {
		return nil, fmt.Errorf("unexpected mailbox agent %q", agent)
	}
	msgs, err := c.conv.Read(ctx, chat, 0, 20)
	if err != nil {
		return nil, err
	}
	var turn string
	for _, m := range msgs {
		if m.Role == conversation.RoleUser {
			turn = m.Content
		}
	}
	// Record order inside the container. A second process starting early
	// cannot pass by finishing late. Each marker lives on private tmpfs.
	const script = `
echo "start $1" >> trace
case "$1" in
 A1)
  echo "$$ $(readlink /proc/$$/ns/pid)" > identity.tmp
  mv identity.tmp identity
  while [ ! -f release ]; do sleep 0.05; done ;;
 B1)
  test ! -e release
  echo "$$ $(readlink /proc/$$/ns/pid)" > identity ;;
 A2) test -f A1.done ;;
 A3) test -f A2.done ;;
 *) exit 2 ;;
esac
echo "end $1" >> trace
touch "$1.done"
printf '%s' "$2"
`
	result, err := c.runtime.ExecSandbox(ctx, ref, provider.SandboxExec{
		Command: []string{"/bin/sh", "-ec", script, "turn", turn, claudeProvenanceOutput},
		Timeout: 30 * time.Second, OutputLimit: 8192,
	})
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("turn %s exited %d", turn, result.ExitCode)
	}
	c.runs.Add(1)
	return &provider.ExecResult{ExecID: ref.RuntimeID + "-" + turn, Reader: io.NopCloser(strings.NewReader(result.Output))}, nil
}

// Requires a disposable Docker host with the local Alpine fixture. No pull,
// network, host mounts, live model calls or shared crew containers.
func TestAgentMailboxIndependentProcessesRealDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	owner := "mailbox-" + strings.ToLower(rand.Text())
	t.Setenv("CREWSHIP_STRANDED_CREWS", "report")
	p, err := docker.New(ctx, docker.Config{InstanceID: owner, ContainerPrefix: owner, OutputBasePath: t.TempDir()}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	image, err := p.DockerClient().ImageInspect(ctx, "alpine:3")
	if err != nil {
		t.Fatal(err)
	}
	c := &mailboxSandboxes{recordingContainer: successContainer(), runtime: p, refs: make(map[string]provider.SandboxRef)}
	bridge, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	c.conv = conv
	lock := bridge.AgentRunLock()
	chats := []string{"chat-m1", "chat-m2", "chat-b"}
	idle := func() bool {
		if !settled(bridge, chats...) || lock.InFlight("agent-2") {
			return false
		}
		bridge.mailbox.mu.Lock()
		defer bridge.mailbox.mu.Unlock()
		return len(bridge.mailbox.waking) == 0
	}
	// On a failed assertion, removing the sandboxes also unblocks any
	// outstanding exec. Let the bridge finish before its files disappear.
	t.Cleanup(func() { waitFor(t, "mailbox workers to exit", idle) })
	for _, agent := range []string{"agent-1", "agent-2"} {
		ref, err := p.CreateSandbox(ctx, provider.SandboxSpec{ID: owner + "-" + agent, ImageID: image.ID, Lifetime: 90 * time.Second, MemoryBytes: 128 << 20, NanoCPUs: 1e9, PIDs: 32})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if err := p.RemoveSandbox(cleanup, ref); err != nil {
				t.Errorf("remove %s: %v", ref.RuntimeID, err)
			}
		})
		c.refs[agent] = ref
	}
	a, b := c.refs["agent-1"], c.refs["agent-2"]
	if a.RuntimeID == "" || b.RuntimeID == "" || a.RuntimeID == b.RuntimeID {
		t.Fatal("expected distinct container IDs")
	}
	probe := func(ref provider.SandboxRef, script string) string {
		t.Helper()
		out, err := p.ExecSandbox(ctx, ref, provider.SandboxExec{Command: []string{"/bin/sh", "-ec", script}, Timeout: 8 * time.Second, OutputLimit: 2048})
		if err != nil || out.ExitCode != 0 {
			t.Fatalf("probe %s: exit %d, %v", ref.RuntimeID, out.ExitCode, err)
		}
		return strings.TrimSpace(out.Output)
	}
	enqueue := func(agent, chat, text string) {
		t.Helper()
		if !lock.TryStart(agent) {
			t.Fatalf("%s unexpectedly busy", agent)
		}
		defer lock.End(agent)
		queueSend(t, bridge, "user-1", chat, text)
	}
	enqueue("agent-1", "chat-m1", "A1")
	const live = `read pid ns < identity; kill -0 "$pid"; test "$(readlink /proc/$pid/ns/pid)" = "$ns"; test ! -e A1.done; cat identity`
	idA := probe(a, `while [ ! -f identity ]; do sleep 0.05; done; `+live)
	queueSend(t, bridge, "user-1", "chat-m2", "A2")
	queueSend(t, bridge, "user-1", "chat-m2", "A3")
	enqueue("agent-2", "chat-b", "B1")
	waitFor(t, "B1 to complete while A1 waits", func() bool {
		return c.runs.Load() == 1 && !lock.InFlight("agent-2") && !bridge.runInFlight("chat-b")
	})
	idB := probe(b, "test -f B1.done; cat identity")
	// PID numbers can repeat in separate PID namespaces.
	pa, pb := strings.Fields(idA), strings.Fields(idB)
	if len(pa) != 2 || len(pb) != 2 || pa[1] == pb[1] || probe(a, live) != idA || !lock.InFlight("agent-1") {
		t.Fatalf("expected live A1 and separate B1: %q, %q", idA, idB)
	}
	t.Logf("B1 completed while A1 blocked: A container=%s pid/ns=%s B container=%s pid/ns=%s", a.RuntimeID, idA, b.RuntimeID, idB)
	check := func(chat string, want ...string) {
		t.Helper()
		msgs, err := conv.Read(ctx, chat, 0, 20)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range msgs {
			if m.Role == conversation.RoleUser || m.Role == conversation.RoleAssistant {
				got = append(got, string(m.Role)+":"+m.Content)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s transcript %q, want %q", chat, got, want)
		}
	}
	check("chat-b", "user:B1", "assistant:hi")
	check("chat-m1", "user:A1")
	check("chat-m2")
	items, err := q.List(ctx, "chat-m2")
	if err != nil || len(items) != 2 || items[0].Content != "A2" || items[1].Content != "A3" {
		t.Fatalf("A queue: %+v, %v", items, err)
	}
	if got := probe(a, "cat trace"); got != "start A1" {
		t.Fatalf("premature start: %q", got)
	}
	probe(a, "touch release")
	waitFor(t, "both mailboxes to settle", func() bool {
		return c.runs.Load() == 4 && idle()
	})
	trace := probe(a, "cat trace")
	t.Logf("A process order: %s", trace)
	if got := trace; got != "start A1\nend A1\nstart A2\nend A2\nstart A3\nend A3" {
		t.Fatalf("A trace: %q", got)
	}
	if got := probe(b, "cat trace"); got != "start B1\nend B1" {
		t.Fatalf("B trace: %q", got)
	}
	check("chat-m1", "user:A1", "assistant:hi")
	check("chat-m2", "user:A2", "assistant:hi", "user:A3", "assistant:hi")
	check("chat-b", "user:B1", "assistant:hi")
	for _, chat := range chats {
		if rows, err := q.List(ctx, chat); err != nil || len(rows) != 0 {
			t.Fatalf("%s queue: %+v, %v", chat, rows, err)
		}
	}
}
