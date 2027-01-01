package server

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/work"
)

// agentStarts counts how often the runtime is asked for the process of an agent.
type agentStarts struct {
	*lateStartContainer
	asked []string
}

func (c *agentStarts) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if cfg.BeforeStart != nil { // only the agent's own process has it
		c.asked = append(c.asked, strings.Join(cfg.Env, " "))
		return nil, provider.ErrExecNotStarted
	}
	script := strings.Join(cfg.Cmd, " ")
	if strings.Contains(script, "tmux has-session") || strings.Contains(script, "crewship_left=") {
		return c.lateStartContainer.Exec(ctx, cfg)
	}
	return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader(""))}, nil
}

// A person closes the work of an agent whose start is unknown, and the server
// restarts. The process may still appear, so no second one may be asked for.
func TestRestartHoldsAnAgentWhoseStartIsUnknown(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"chat", "background"} {
		for _, resolved := range []string{"never", "before the restart", "between two restarts"} {
			for _, release := range []string{"ruled out", "container gone"} {
				t.Run(kind+"/marked as failed "+resolved+"/"+release, func(t *testing.T) {
					t.Parallel()
					s, store, _ := restartedChatServer(t, "ABSENT", true)
					ctr := &agentStarts{lateStartContainer: &lateStartContainer{recoveredProbeContainer: s.container.(*recoveredProbeContainer)}}
					record, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
					if err != nil {
						t.Fatal(err)
					}
					records, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
					if err != nil {
						t.Fatal(err)
					}
					defer records.Close()
					if err := records.Set(t.Context(), "agent_runs", interruptedRun, record); err != nil {
						t.Fatal(err)
					}
					s.state, s.container = records, ctr
					changeRun(t, s, func(r *orchestrator.RunState) { r.StartingExecID = "agent-exec" })
					if kind == "background" {
						mustExec(t, s.db, `UPDATE work_items SET source='schedule', domain_kind='scheduled_run' WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, interruptedRun)
					}
					resolve := func() {
						t.Helper()
						var id string
						var generation int64
						if err := s.db.QueryRow(`SELECT id, generation FROM work_items`).Scan(&id, &generation); err != nil {
							t.Fatal(err)
						}
						if err := store.Resolve(t.Context(), id, generation, work.StateFailed, "user", "checked"); err != nil {
							t.Fatal(err)
						}
					}
					if resolved == "before the restart" {
						resolve()
					}
					run := func(id, agent string) error {
						return s.orchestrator.RunAgent(t.Context(), orchestrator.AgentRunRequest{
							RunID: id, ChatID: "chat", AgentID: agent, AgentSlug: agent, AgentRole: "AGENT", WorkspaceID: "ws", ContainerID: "runtime",
							CLIAdapter: "CLAUDE_CODE", UserMessage: "hello", TimeoutSecs: 5, SkipSidecar: true, SkipConvHistory: true, NoAdmissionWait: true,
						}, func(orchestrator.AgentEvent) {})
					}
					for _, restart := range []string{"first", "second"} {
						s.recoveredRuntimes = nil
						s.orchestrator = orchestrator.New(ctr, s.state, s.logger)
						s.recoverOrphanedRuns(t.Context())
						s.reconcileRecoveredRuntimes(t.Context())
						ctr.asked = nil
						err := run("msg_"+restart, "agent")
						if len(ctr.asked) != 0 {
							t.Errorf("after the %s restart a second process was asked for (%v)", restart, err)
						} else if !errors.Is(err, orchestrator.ErrAgentDetachedBusy) {
							t.Fatalf("after the %s restart the run was refused with %v", restart, err)
						}
						ctr.asked = nil
						if err := run("other_"+restart, "other"); len(ctr.asked) != 1 {
							t.Fatalf("another agent is held too: %v", err)
						}
						if restart == "first" && resolved == "between two restarts" {
							resolve()
						}
					}
					if resolved != "never" {
						var state string
						if err := s.db.QueryRow(`SELECT state FROM work_items WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, interruptedRun).Scan(&state); err != nil || state != string(work.StateFailed) {
							t.Fatalf("the person's decision became %s, %v", state, err)
						}
					}
					if release == "ruled out" {
						ctr.rulesOut = true
					} else {
						ctr.state = "stopped"
					}
					for range 3 {
						s.reconcileRecoveredRuntimes(t.Context())
					}
					ctr.state, ctr.asked = "", nil
					if err := run("msg_after", "agent"); len(ctr.asked) != 1 {
						t.Fatalf("the agent stays held after the proof: %v", err)
					}
					// The same container runs again and can prove nothing any more.
					ctr.rulesOut, ctr.asked, s.recoveredRuntimes = false, nil, nil
					s.orchestrator = orchestrator.New(ctr, s.state, s.logger)
					s.recoverOrphanedRuns(t.Context())
					if err := run("msg_later", "agent"); len(ctr.asked) != 1 {
						t.Fatalf("a further restart holds the agent again: %v", err)
					}
				})
			}
		}
	}
}
