//go:build linux

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/ws"
)

// The production observer launches os.Executable. This test-only private mode
// executes the real detached capture engine with a synthetic provider, so the
// RunAgent test exercises admission, handoff, stream parsing and all defers.
func init() {
	if len(os.Args) != 2 || os.Args[1] != "--internal-run-capture" {
		return
	}
	input, err := runoutput.ReadHostInput(os.Stdin)
	var fixture struct {
		Polling             bool   `json:"polling"`
		TestFixture         bool   `json:"test_fixture"`
		Delay               bool   `json:"delay"`
		CompletionPath      string `json:"completion_path"`
		StopPath            string `json:"stop_path"`
		ProviderStopReceipt bool   `json:"provider_stop_receipt"`
		HelperStopFails     bool   `json:"helper_stop_fails"`
		Output              string `json:"output"`
	}
	parseErr := json.Unmarshal(input.Authority, &fixture)
	if err != nil || parseErr != nil || !fixture.TestFixture {
		os.Exit(125)
	}
	stopDirectory := ""
	if fixture.ProviderStopReceipt {
		stopDirectory = input.Directory
	}
	_, err = runoutput.CaptureHost(context.Background(), input, runAgentHostExecutor{polling: fixture.Polling, delay: fixture.Delay, stopPath: fixture.StopPath, stopDirectory: stopDirectory, stopFails: fixture.HelperStopFails, output: fixture.Output})
	// At its limit the helper cuts the output off, and says so.
	if err != nil && !fixture.HelperStopFails && fixture.Output != "breaks" && time.Now().Before(input.Deadline) {
		os.Exit(125)
	}
	// Terminal output precedes capacity settlement; signal only after all capture writes finish.
	if fixture.CompletionPath != "" {
		if err := os.WriteFile(fixture.CompletionPath, []byte("complete\n"), 0600); err != nil {
			os.Exit(125)
		}
	}
	os.Exit(0)
}

type runAgentHostExecutor struct {
	polling       bool
	delay         bool
	stopPath      string
	stopDirectory string
	stopFails     bool
	unproven      bool   // the stop ends the agent, but confirms nothing
	forgotten     bool   // the runtime knows nothing of the exec once it has ended
	output        string // "floods" or "breaks" once the agent is at work
}

func runAgentHostOutputRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	// Temp roots may use system aliases such as Darwin's /var and /tmp.
	// Positive fixtures admit the real directory; rejection tests add their own alias.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func (e runAgentHostExecutor) Start(context.Context, runoutput.HostCommand) (*runoutput.HostExecution, error) {

	prefix := ""
	if e.polling {
		prefix = pollingStream(claudePoll)
	}
	if e.stopPath != "" {
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, prefix+`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"working"}}}`+"\n")
			line := `{"type":"system","subtype":"status","note":"` + strings.Repeat("x", 32<<10) + `"}` + "\n"
			if e.output == "breaks" {
				_, _ = io.WriteString(writer, line)
				_ = writer.CloseWithError(errors.New("connection to the runtime lost"))
				return
			}
			if e.output == "floods" {
				for range (runoutput.DefaultLimit + 8<<20) / len(line) {
					if _, err := io.WriteString(writer, line); err != nil {
						return
					}
				}
				_, _ = io.WriteString(writer, `{"type":"result","subtype":"success","is_error":false,"result":"working"}`+"\n")
				_ = os.WriteFile(e.stopPath+".done", nil, 0600)
				_ = writer.Close()
				return
			}
			for {
				if _, err := os.Stat(e.stopPath); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			_ = writer.Close()
		}()
		return &runoutput.HostExecution{ID: "host-heavy-exec", Stdout: reader, Stderr: io.NopCloser(strings.NewReader(""))}, nil
	}

	stdout := prefix + `{"type":"result","subtype":"success","is_error":false,"result":"complete","usage":{"input_tokens":5,"output_tokens":2}}` + "\n"
	var reader io.ReadCloser = io.NopCloser(strings.NewReader(stdout))
	if e.delay {
		r, w := io.Pipe()
		reader = r
		go func() { time.Sleep(300 * time.Millisecond); _, _ = io.WriteString(w, stdout); _ = w.Close() }()
	}
	return &runoutput.HostExecution{ID: "host-heavy-exec", Stdout: reader, Stderr: io.NopCloser(strings.NewReader(`{"type":"result","is_error":true}` + "\n"))}, nil
}
func (e runAgentHostExecutor) Inspect(_ context.Context, id string) (bool, int, error) {
	if id != "host-heavy-exec" {
		return false, 0, errors.New("wrong execution identity")
	}
	if e.stopPath != "" {
		if _, err := os.Stat(e.stopPath); err != nil {
			_, err = os.Stat(e.stopPath + ".done")
			return err != nil, 0, nil
		}
		if e.forgotten {
			return false, 0, provider.ErrExecNotFound
		}
		return false, 143, nil
	}
	return false, 0, nil
}
func (e runAgentHostExecutor) Stop(_ context.Context, id string) error {
	if id != "host-heavy-exec" {
		return errors.New("wrong execution identity")
	}
	if e.stopFails {
		return errors.New("the runtime did not take the stop")
	}
	if e.stopPath != "" {
		if e.stopDirectory != "" {
			if err := runoutput.RequestHostStop(e.stopDirectory); err != nil {
				return err
			}
		}
		if err := os.WriteFile(e.stopPath, []byte("stop"), 0600); err != nil {
			return err
		}
		if e.stopDirectory != "" && !e.unproven {
			return runoutput.RecordHostStopConfirmed(e.stopDirectory, id)
		}
		return nil
	}
	return errors.New("fixture should complete naturally")
}

type runAgentHostProvider struct {
	polling bool
	*covContainer
	prepared            []provider.ExecConfig
	delay               bool
	completionPath      string
	stopPath            string
	providerStopReceipt bool
	stopUnproven        bool
	execForgotten       bool
	helperStopFails     bool
	output              string
	stopsToFail         atomic.Int64  // of the server's own stops
	prepareDelay        time.Duration // of each exec that prepares the container
}

func (p *runAgentHostProvider) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	time.Sleep(p.prepareDelay)
	return p.covContainer.Exec(ctx, cfg)
}

func (*runAgentHostProvider) SupportsHostCapture() bool { return true }

func (*runAgentHostProvider) HostCaptureStartEnded(context.Context, json.RawMessage, string) (bool, error) {
	return false, nil
}

func (p *runAgentHostProvider) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: id, State: "running"}, nil
}

func (*runAgentHostProvider) QualifyHostCapture(context.Context, string) (bool, error) {
	return true, nil
}
func (p *runAgentHostProvider) PrepareHostCapture(_ context.Context, cfg provider.ExecConfig, _ string, _ []string) (string, json.RawMessage, error) {
	p.prepared = append(p.prepared, cfg)
	fixture := map[string]any{"test_fixture": true, "delay": p.delay}
	fixture["polling"] = p.polling
	fixture["helper_stop_fails"] = p.helperStopFails
	fixture["output"] = p.output
	fixture["provider_stop_receipt"] = p.providerStopReceipt
	if p.stopPath != "" {
		fixture["stop_path"] = p.stopPath
	}
	if p.completionPath != "" {
		fixture["completion_path"] = p.completionPath
	}
	authority, _ := json.Marshal(fixture)
	return "unix:///synthetic-test-only", authority, nil
}
func (p *runAgentHostProvider) RestoreHostCapture(input runoutput.HostInput, _ string) (runoutput.HostExecutor, io.Closer, error) {
	if p.stopPath != "" {
		stopDirectory := ""
		if p.providerStopReceipt {
			stopDirectory = input.Directory
		}
		// The capture names its own agent: a test can have several at work.
		var own struct {
			StopPath string `json:"stop_path"`
		}
		if err := json.Unmarshal(input.Authority, &own); err != nil {
			return nil, nil, err
		}
		return runAgentHostExecutor{stopPath: own.StopPath, stopDirectory: stopDirectory, stopFails: p.stopsToFail.Add(-1) >= 0, unproven: p.stopUnproven, forgotten: p.execForgotten}, io.NopCloser(strings.NewReader("")), nil
	}
	return nil, nil, errors.New("completed fixture must not restore")
}

func TestHostRunAgentCompletesThroughDetachedHelperAndPreservesLiteralLaunch(t *testing.T) {
	requireProtectedHostTestUID(t)
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	completionPath := filepath.Join(t.TempDir(), "capture-complete")
	p := &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), completionPath: completionPath, polling: true}
	o := New(p, state, covQuietLogger())
	o.ipcToken = "fixture-key"
	o.SetHostOutputRoot(runAgentHostOutputRoot(t))
	req := covRunReq()
	req.UserMessage = "literal $(never); ' quoted"
	req.RunID = "host-runagent-fixture"
	req.InteractiveChat = true
	starts := 0
	req.OnExecStarted = func(id string) {
		starts++
		if id != "host-heavy-exec" {
			t.Errorf("wrong execID %q", id)
		}
	}
	calls := 0
	if err := o.RunAgent(t.Context(), req, func(e AgentEvent) {
		if e.Type == "tool_call" {
			calls++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if calls != pollCount {
		t.Fatalf("received %d polls", calls)
	}
	if starts != 1 || len(p.prepared) != 1 {
		t.Fatalf("starts=%d captures=%d", starts, len(p.prepared))
	}
	cfg := p.prepared[0]
	if cfg.User != "1001:1001" || cfg.WorkingDir == "" || len(cfg.Cmd) == 0 || cfg.Cmd[0] != "claude" {
		t.Fatalf("launch changed: %+v", cfg)
	}
	foundPrompt, foundHome := false, false
	for _, arg := range cfg.Cmd {
		if arg == req.UserMessage {
			foundPrompt = true
		}
	}
	for _, env := range cfg.Env {
		if strings.HasPrefix(env, "HOME=") && strings.Contains(env, req.RunID) {
			foundHome = true
		}
	}
	if !foundPrompt || !foundHome {
		t.Fatalf("literal prompt/HOME lost: prompt=%v home=%v", foundPrompt, foundHome)
	}
	raw, err := state.Get(t.Context(), "agent_runs", req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "completed" || run.ExecID != "host-heavy-exec" || run.Output == nil || run.Output.Version != 2 {
		t.Fatalf("terminal state: %+v", run)
	}
	if _, _, found := runHomeLocation(req.RunID); found {
		t.Fatal("natural completion leaked HOME registry")
	}
	if _, held := o.detachedHoldRunID(req.AgentID); held {
		t.Fatal("natural completion leaked detached hold")
	}
	if err := o.RunAgent(t.Context(), req, nil); !errors.Is(err, ErrRunAlreadyOwned) {
		t.Fatalf("duplicate identity relaunched: %v", err)
	}
	awaitRunAgentHostFixtureCompletion(t, completionPath, time.Now().Add(3*time.Second))
}

func TestHostRunAgentObserverCancellationRetainsHomeThenRecoversResult(t *testing.T) {
	requireProtectedHostTestUID(t)
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	outputRoot := runAgentHostOutputRoot(t)
	// Keep completion outside the spool whose TempDir teardown must await the helper.
	completionPath := filepath.Join(t.TempDir(), "capture-complete")
	p := &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), delay: true, completionPath: completionPath}
	o := New(p, state, covQuietLogger())
	o.ipcToken = "fixture-key"
	o.SetHostOutputRoot(outputRoot)
	o.detachedPollInterval = time.Millisecond
	req := covRunReq()
	req.RunID = "host-runagent-detach"
	terminalObserved := false
	req.OnExecTerminal = func(int) { terminalObserved = true }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req.OnExecStarted = func(string) { o.LeaveRuns(); cancel() } // the server goes down
	if err := o.RunAgent(ctx, req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatalf("observer cancellation=%v", err)
	}
	if terminalObserved {
		t.Fatal("observer cancellation manufactured terminal proof")
	}
	if _, _, found := runHomeLocation(req.RunID); !found {
		t.Fatal("observer cancellation removed live HOME")
	}
	if _, held := o.detachedHoldRunID(req.AgentID); !held {
		t.Fatal("observer cancellation released live occupancy")
	}
	var run RunState
	deadline := time.Now().Add(3 * time.Second)
	for {
		raw, err := state.Get(t.Context(), "agent_runs", req.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &run); err != nil {
			t.Fatal(err)
		}
		snapshot, err := o.ReadRetainedRunResult(t.Context(), run)
		if err == nil && snapshot.Complete {
			if snapshot.Result.ExitCode != 0 || snapshot.Result.Reason != "exited" {
				t.Fatalf("detached result=%+v", snapshot)
			}
			if err := o.AcknowledgeRetainedRunResult(t.Context(), run, snapshot); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached helper did not finish: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	for {
		if _, held := o.detachedHoldRunID(req.AgentID); !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("natural capture did not release hold")
		}
		time.Sleep(time.Millisecond)
	}
	if _, _, found := runHomeLocation(req.RunID); found {
		t.Fatal("terminal host hold leaked HOME")
	}
	raw, err := state.Get(t.Context(), "agent_runs", req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "completed" {
		t.Fatalf("recovered state=%s", run.Status)
	}
	// Keep the existing recovery deadline, including this final fixture join.
	awaitRunAgentHostFixtureCompletion(t, completionPath, deadline)
}

// Terminal output and released holds precede the capture helper's final writes.
// This fixture marker is emitted only after CaptureHost returns.
func awaitRunAgentHostFixtureCompletion(t *testing.T, completionPath string, deadline time.Time) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	limit := time.NewTimer(time.Until(deadline))
	defer limit.Stop()
	for {
		data, err := os.ReadFile(completionPath)
		if err == nil && string(data) == "complete\n" {
			break
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-tick.C:
		case <-limit.C:
			t.Fatal("capture helper did not finish filesystem writes")
		}
	}
}

func TestHostRunAgentExplicitStopRequiresRetainedTerminal(t *testing.T) {
	testHostRunAgentExplicitStop(t, false, false)
}

func TestHostRunAgentExplicitStopConfirmsProviderCancelledReceipt(t *testing.T) {
	testHostRunAgentExplicitStop(t, true, false)
}

func TestHostRunAgentPollingStop(t *testing.T) {
	testHostRunAgentExplicitStop(t, false, true)
}

// A background run that repeats one call is stopped through its exact exec. What it ended as is left to recovery, and
// until then the agent stays taken.
func TestHostRunAgentBackgroundLoopStopsAndKeepsOwnership(t *testing.T) {
	requireProtectedHostTestUID(t)
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	stopPath := filepath.Join(t.TempDir(), "stop-exact-exec")
	completion := filepath.Join(t.TempDir(), "complete")
	defer func() {
		_ = os.WriteFile(stopPath, []byte("cleanup"), 0600)
		awaitRunAgentHostFixtureCompletion(t, completion, time.Now().Add(3*time.Second))
	}()
	p := &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), stopPath: stopPath, completionPath: completion, polling: true}
	o := New(p, state, covQuietLogger())
	o.ipcToken = "fixture-key"
	o.SetHostOutputRoot(runAgentHostOutputRoot(t))
	req := covRunReq()
	req.RunID = "host-background-loop"
	err = o.RunAgent(t.Context(), req, nil)
	if !errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatalf("loop was not left to recovery: %v", err)
	}
	if _, err := os.Stat(stopPath); err != nil {
		t.Fatal("exact provider stop never occurred", err)
	}
	raw, _ := state.Get(t.Context(), "agent_runs", req.RunID)
	var run RunState
	_ = json.Unmarshal(raw, &run)
	if run.Status != "running" {
		t.Fatalf("unproven end stored as %s", run.Status)
	}
}

func testHostRunAgentExplicitStop(t *testing.T, providerStopReceipt, polling bool) {
	t.Helper()
	requireProtectedHostTestUID(t)
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	stopPath := filepath.Join(t.TempDir(), "stop-exact-exec")
	completion := filepath.Join(t.TempDir(), "complete")
	defer func() {
		_ = os.WriteFile(stopPath, []byte("cleanup"), 0600)
		awaitRunAgentHostFixtureCompletion(t, completion, time.Now().Add(3*time.Second))
	}()
	p := &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), stopPath: stopPath, completionPath: completion, providerStopReceipt: providerStopReceipt, polling: polling}
	o := New(p, state, covQuietLogger())
	o.ipcToken = "fixture-key"
	o.SetHostOutputRoot(runAgentHostOutputRoot(t))
	req := covRunReq()
	req.RunID = "host-explicit-stop"
	req.InteractiveChat = polling
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	if !polling {
		req.OnExecStarted = func(string) { cancel(ws.ErrExplicitStopRequested) }
	}
	var completedAt string
	req.CapturedExit = func(at string) { completedAt = at }
	var observed []int
	req.OnExecTerminal = func(code int) { observed = append(observed, code) }
	calls := 0
	err = o.RunAgent(ctx, req, func(e AgentEvent) {
		if polling && e.Type == "tool_call" {
			calls++
			if calls == 60 {
				cancel(ws.ErrExplicitStopRequested)
			}
		}
	})
	if polling && calls < 60 {
		t.Fatalf("only %d calls before stop: %v", calls, err)
	}
	if !errors.Is(err, ErrExecutionStopConfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("explicit protected stop not confirmed: %v", err)
	}
	if completedAt == "" {
		t.Fatal("protected stop lost captured completion time")
	}
	if len(observed) != 1 || observed[0] != 143 {
		t.Fatalf("protected confirmed exit callback=%v", observed)
	}
	if _, err := os.Stat(stopPath); err != nil {
		t.Fatal("exact provider stop never occurred", err)
	}
	if _, held := o.detachedHoldRunID(req.AgentID); held {
		t.Fatal("confirmed stop retained occupancy")
	}
	if _, _, found := runHomeLocation(req.RunID); found {
		t.Fatal("confirmed stop retained HOME")
	}
	awaitRunAgentHostFixtureCompletion(t, completion, time.Now().Add(3*time.Second))
	raw, _ := state.Get(t.Context(), "agent_runs", req.RunID)
	var run RunState
	_ = json.Unmarshal(raw, &run)
	if run.Status != "cancelled" {
		t.Fatalf("stop state=%s", run.Status)
	}
	snapshot, err := o.ReadRetainedRunResult(t.Context(), run)
	wantReason := "exited"
	if providerStopReceipt {
		wantReason = "execution_cancelled"
	}
	if err != nil || !snapshot.Complete || snapshot.Result.ExitCode != 143 || snapshot.Result.Reason != wantReason {
		t.Fatalf("authoritative terminal missing: %+v %v", snapshot, err)
	}
}
