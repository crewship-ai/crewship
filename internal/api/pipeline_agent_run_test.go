package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// agentRunRig is a routine whose one step really sends a request out, started
// by an agent whose own run is proven.
type agentRunRig struct {
	t     *testing.T
	db    *sql.DB
	h     *PipelineHandler
	ws    string
	sends atomic.Int64
	hold  chan struct{} // nil answers at once
	out   *httptest.Server
	stop  context.CancelFunc
}

type sendingRunner struct{ url string }

func (s sendingRunner) RunStep(ctx context.Context, _ pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, strings.NewReader("report"))
	if err != nil {
		return pipeline.AgentStepResult{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return pipeline.AgentStepResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return pipeline.AgentStepResult{Output: string(body)}, err
}

const agentRunSendDef = `{"dsl_version":"1.0","name":"send","concurrency_key":"one","max_concurrent":1,"steps":[{"id":"send","type":"agent_run","agent_slug":"sender","prompt":"send"}]}`

func newAgentRunRig(t *testing.T) *agentRunRig {
	t.Helper()
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	r := &agentRunRig{t: t, db: db, ws: seedTestWorkspace(t, db, user)}
	seedAgentRunRows(t, db, r.ws, agentRunSendDef)
	r.serve(true)
	return r
}

func seedAgentRunRows(t *testing.T, db *sql.DB, ws, def string) {
	t.Helper()
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('ar-crew',?,'Crew','ar-crew')`, ws)
	for _, id := range []string{"ar-agent", "ar-other"} {
		execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,'ar-crew',?,?)`, id, ws, id, id)
	}
	execOrFatal(t, db, `UPDATE agents SET slug='sender' WHERE id='ar-agent'`)
	for run, agent := range map[string]string{"ar-source": "ar-agent", "ar-source-2": "ar-agent", "ar-source-other": "ar-other"} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
 VALUES(?,?,?,?,'run.started','orchestrator','started','{"trigger_type":"SCHEDULED","host_admitted":true}')`, "start-"+run, ws, agent, run)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	execOrFatal(t, db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id,created_at,updated_at,last_test_run_at)
 VALUES('ar-pipe',?,'send','send',?,'hash','ar-crew',?,?,?)`, ws, def, now, now, now)
}

// serve starts the counting receiver and a handler, as a server start does.
func (r *agentRunRig) serve(answer bool) {
	r.t.Helper()
	if r.out == nil {
		r.out = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = io.Copy(io.Discard, req.Body)
			r.sends.Add(1)
			if r.hold != nil {
				select {
				case <-r.hold:
				case <-req.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, "delivered")
		}))
		r.t.Cleanup(r.out.Close)
	}
	r.h = NewPipelineHandler(r.db, newTestLogger(), sendingRunner{r.out.URL}, nil)
	r.h.runTokenSecret = "agent-run-test-secret"
	r.h.SetRunStore(pipeline.NewRunStore(r.db))
	r.h.SetRunRegistry(pipeline.NewRunRegistry())
	life, stop := context.WithCancel(context.Background())
	r.stop = stop
	r.t.Cleanup(stop)
	r.h.SetLifecycleContext(life)
	r.h.agentAnswerWithin, r.h.agentStopEvery = 5*time.Second, 20*time.Millisecond
	if !answer {
		r.h.agentAnswerWithin = 300 * time.Millisecond
	}
}

type agentRunReply struct {
	Code    int
	RunID   string `json:"run_id"`
	Status  string `json:"status"`
	Output  string `json:"output"`
	Error   string `json:"error"`
	Message string `json:"message"`
	Token   string `json:"waitpoint_token"`
	Retry   string `json:"-"` // the Retry-After header
}

func (r *agentRunRig) callAs(ctx context.Context, agent, source string, more map[string]any) agentRunReply {
	body := map[string]any{"workspace_id": r.ws, "slug": "send", "invoking_crew_id": "ar-crew", "invoking_agent_id": agent,
		"source_run_id": source, "inputs": map[string]any{"b": 2, "a": map[string]any{"y": 1, "x": "ř"}}}
	for k, v := range more {
		body[k] = v
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", jsonBody(body))
	req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(
		internaltoken.DeriveAgentRunKey("agent-run-test-secret", r.ws, "ar-crew"), r.ws, agent, source))
	rr := httptest.NewRecorder()
	r.h.InternalRun(rr, req)
	out := agentRunReply{Code: rr.Code, Retry: rr.Header().Get("Retry-After")}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		r.t.Errorf("answer %d %q: %v", rr.Code, rr.Body, err)
	}
	return out
}

func (r *agentRunRig) call(more map[string]any) agentRunReply {
	return r.callAs(r.t.Context(), "ar-agent", "ar-source", more)
}

func (r *agentRunRig) mustSend(want int64) {
	r.t.Helper()
	if got := r.sends.Load(); got != want {
		r.t.Fatalf("sent out %d times, want %d", got, want)
	}
}

func (r *agentRunRig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	r.t.Fatalf("%s did not happen", what)
}

// A step longer than the agent's request: the agent gets the id in time, the
// run goes on, and asking or repeating leads to that run.
func TestAgentRunOutlivesItsRequest(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	r.serve(false)
	began := time.Now()
	first := r.call(nil)
	if took := time.Since(began); first.Code != http.StatusAccepted || first.Status != "RUNNING" || first.RunID == "" || took > 3*time.Second {
		t.Fatalf("after %s: %+v", took, first)
	}
	if !strings.Contains(first.Message, "run_id "+first.RunID) {
		t.Errorf("the answer does not say how to ask: %q", first.Message)
	}
	if again := r.call(nil); again.RunID != first.RunID || again.Status != "RUNNING" {
		t.Fatalf("repeated while running: %+v", again)
	}
	close(r.hold)
	r.eventually("the end of the run", func() bool {
		return r.call(map[string]any{"run_id": first.RunID}).Status == "COMPLETED"
	})
	done := r.call(map[string]any{"run_id": first.RunID})
	if done.Code != http.StatusOK || done.Output != "delivered" {
		t.Fatalf("result: %+v", done)
	}
	r.mustSend(1)
}

// The client goes away before any answer, which used to stop the run.
func TestAgentRunGoesOnWhenTheClientLeaves(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	ctx, leave := context.WithCancel(t.Context())
	answered := make(chan struct{})
	go func() { defer close(answered); r.callAs(ctx, "ar-agent", "ar-source", nil) }()
	r.eventually("the sending", func() bool { return r.sends.Load() == 1 })
	leave()
	<-answered
	close(r.hold)
	if again := r.call(nil); again.Status != "COMPLETED" || again.Output != "delivered" {
		t.Fatalf("after the client left: %+v", again)
	}
	r.mustSend(1)
}

func TestAgentRunSameRequestIsOneRun(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	replies := make([]agentRunReply, 6)
	var wg sync.WaitGroup
	for i := range replies {
		wg.Go(func() { replies[i] = r.call(nil) })
	}
	r.eventually("the sending", func() bool { return r.sends.Load() > 0 })
	close(r.hold)
	wg.Wait()
	for _, got := range replies {
		if got.Status != "COMPLETED" || got.RunID == "" || got.RunID != replies[0].RunID {
			t.Errorf("one of the same requests: %+v, first %s", got, replies[0].RunID)
		}
	}
	r.mustSend(1)

	// Long after the end, over a restart and past the life of ordinary keys.
	execOrFatal(t, r.db, `UPDATE pipeline_run_idempotency SET created_at=datetime('now','-3 days'),expires_at=strftime('%Y-%m-%dT%H:%M:%fZ',expires_at,'-3 days')`)
	execOrFatal(t, r.db, `UPDATE pipeline_runs SET started_at=strftime('%Y-%m-%dT%H:%M:%fZ','now','-3 days')`)
	r.serve(true)
	store := pipeline.NewIdempotencyStore(r.db)
	for i := range 200 { // the sweep of expired keys is sampled, 1 in 20
		if _, _, err := store.LookupOrReserve(t.Context(), r.ws, "other-"+string(rune('a'+i%26))+time.Now().String(), pipeline.NewRunID(), "ar-pipe", time.Nanosecond); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.call(nil); got.RunID != replies[0].RunID || got.Output != "delivered" {
		t.Fatalf("three days later: %+v", got)
	}
	// The run is cleaned up while the agent still works: nothing starts again.
	if _, err := pipeline.SweepRunRetention(t.Context(), r.db, nil, r.ws, 1, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.call(nil); got.Code != http.StatusGone || got.RunID != "" {
		t.Fatalf("after the cleanup: %+v", got)
	}
	r.mustSend(1)
}

func TestAgentRunAgainOnPurpose(t *testing.T) {
	r := newAgentRunRig(t)
	a := r.call(nil)
	after := func(id string) agentRunReply { return r.call(map[string]any{"again_after": id}) }
	var both [2]agentRunReply // two successors of A at once are one run
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() { both[i] = after(a.RunID) })
	}
	wg.Wait()
	b := both[0]
	if b.Status != "COMPLETED" || b.RunID == a.RunID || both[1].RunID != b.RunID {
		t.Fatalf("A %+v, successors %+v", a, both)
	}
	r.mustSend(2)
	c := after(b.RunID)
	if c.Status != "COMPLETED" || c.RunID == a.RunID || c.RunID == b.RunID {
		t.Fatalf("C: %+v", c)
	}
	r.mustSend(3)
	if late := after(a.RunID); late.RunID != b.RunID {
		t.Errorf("late repeat after A: %+v, want B %s", late, b.RunID)
	}
	// Also when A itself is no longer there to check.
	execOrFatal(t, r.db, `DELETE FROM pipeline_runs WHERE id=?`, a.RunID)
	if late := after(a.RunID); late.RunID != b.RunID {
		t.Errorf("late repeat after a removed A: %+v", late)
	}
	for name, more := range map[string]map[string]any{
		"empty":        {"again_after": ""},
		"unknown":      {"again_after": "run_nobody"},
		"other inputs": {"again_after": b.RunID, "inputs": map[string]any{"a": "different"}},
		"empty run id": {"run_id": ""},
		"both at once": {"run_id": b.RunID, "again_after": b.RunID},
	} {
		if got := r.call(more); got.Code != http.StatusBadRequest || got.RunID != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	r.mustSend(3)
}

// A run is shown and continued only for the exact run that started it.
func TestAgentRunBelongsToItsSourceRun(t *testing.T) {
	r := newAgentRunRig(t)
	mine := r.call(nil)
	for _, who := range [][2]string{{"ar-agent", "ar-source-2"}, {"ar-other", "ar-source-other"}} {
		if got := r.callAs(t.Context(), who[0], who[1], map[string]any{"run_id": mine.RunID}); got.Code != http.StatusNotFound || got.Output != "" {
			t.Errorf("%v reads it: %+v", who, got)
		}
		if got := r.callAs(t.Context(), who[0], who[1], map[string]any{"again_after": mine.RunID}); got.Code != http.StatusBadRequest {
			t.Errorf("%v continues it: %+v", who, got)
		}
	}
	r.mustSend(1)
	if got := r.callAs(t.Context(), "ar-agent", "ar-source-2", nil); got.RunID == mine.RunID || got.Status != "COMPLETED" {
		t.Errorf("another source run: %+v", got)
	}
	r.mustSend(2)
	// Other keys decide about other runs, so a changed secret must admit nobody.
	r.h.runTokenSecret = "changed"
	if got := r.call(nil); got.Code == http.StatusOK || got.Code == http.StatusAccepted {
		t.Errorf("after the secret changed: %+v", got)
	}
	r.h.runTokenSecret = "agent-run-test-secret"
	execOrFatal(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary) VALUES('end',?,'ar-agent','ar-source','run.completed','orchestrator','done')`, r.ws)
	for _, more := range []map[string]any{nil, {"run_id": mine.RunID}} {
		if got := r.call(more); got.Code < 400 {
			t.Errorf("after the source run ended: %+v", got)
		}
	}
	r.mustSend(2)
}

// A failed run is a run: repeating the request returns the failure.
func TestAgentRunKeepsItsFailure(t *testing.T) {
	r := newAgentRunRig(t)
	r.out.Close()
	first := r.call(nil)
	if first.Status != "FAILED" {
		t.Fatalf("first: %+v", first)
	}
	r.out = nil
	r.serve(true)
	if again := r.call(nil); again.RunID != first.RunID || again.Status != "FAILED" || again.Error != "" {
		t.Fatalf("repeated: %+v", again)
	}
	r.mustSend(0)
}

// One attempt is refused, another holds the same reservation. The refused one
// must not give the reservation away.
func TestAgentRunRefusedStartKeepsItsID(t *testing.T) {
	r := newAgentRunRig(t)
	_, release, err := r.h.runs.Acquire(t.Context(), pipeline.AcquireOpts{RunID: "busy", WorkspaceID: r.ws, PipelineID: "ar-pipe", ConcurrencyKey: "one", MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.call(nil); got.Code != http.StatusTooManyRequests {
		t.Fatalf("while busy: %+v", got)
	}
	var reserved string
	if err := r.db.QueryRow(`SELECT run_id FROM pipeline_run_idempotency`).Scan(&reserved); err != nil {
		t.Fatalf("the refused start gave its reservation back: %v", err)
	}
	release()
	r.hold = make(chan struct{})
	var both [2]agentRunReply
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() { both[i] = r.call(nil) })
	}
	r.eventually("the sending", func() bool { return r.sends.Load() > 0 })
	close(r.hold)
	wg.Wait()
	for _, got := range append(both[:], r.call(nil)) {
		if got.RunID != reserved || got.Status != "COMPLETED" {
			t.Errorf("after the refusal: %+v, want run %s", got, reserved)
		}
	}
	r.mustSend(1)
}

// Stopping the agent stops the routine it started; its ordinary end does not.
func TestAgentRunStopsWithItsAgent(t *testing.T) {
	for kind, want := range map[string]string{"run.cancelled": "cancelled", "run.completed": "completed"} {
		t.Run(kind, func(t *testing.T) {
			r := newAgentRunRig(t)
			r.hold = make(chan struct{})
			r.serve(false)
			run := r.call(nil)
			execOrFatal(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary) VALUES('end',?,'ar-agent','ar-source',?,'user','end')`, r.ws, kind)
			if kind == "run.completed" {
				time.Sleep(150 * time.Millisecond) // several looks at the agent run
				close(r.hold)
			}
			status := ""
			r.eventually("the end of the routine", func() bool {
				_ = r.db.QueryRow(`SELECT status FROM pipeline_runs WHERE id=?`, run.RunID).Scan(&status)
				return status != "running"
			})
			if status != want {
				t.Errorf("routine %s, want %s", status, want)
			}
			r.mustSend(1)
		})
	}
}

// The server stops while the routine runs. The repeated request finds that run.
func TestAgentRunOverARestart(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	r.serve(false)
	first := r.call(nil)
	r.stop()
	r.eventually("the stop", func() bool { return !r.h.runs.IsLive(first.RunID) })
	r.serve(false)
	if again := r.call(nil); again.RunID != first.RunID {
		t.Fatalf("after the restart: %+v, want run %s", again, first.RunID)
	}
	r.mustSend(1)
}

func TestAgentRunReportsAPersonsDecision(t *testing.T) {
	r := newAgentRunRig(t)
	waits := pipeline.NewSQLWaitpointStore(r.db)
	t.Cleanup(waits.Close)
	r.h.SetWaitpointStore(waits)
	execOrFatal(t, r.db, `UPDATE pipelines SET definition_json='{"dsl_version":"1.0","name":"send","steps":[{"id":"ask","type":"wait","wait":{"kind":"approval","approval_prompt":"Send?"}}]}'`)
	first := r.call(nil)
	for name, more := range map[string]map[string]any{"repeated": nil, "asked": {"run_id": first.RunID}} {
		if got := r.call(more); got.Status != "WAITING" || got.RunID != first.RunID || got.Token == "" || got.Token != first.Token {
			t.Errorf("%s: %+v, first %+v", name, got, first)
		}
	}
	r.mustSend(0)
}

// holdStarts stops every start before anything of it is written, the way slow
// checks would. The channel lets them go; entered counts them.
func (r *agentRunRig) holdStarts() (gate chan struct{}, entered *atomic.Int64) {
	gate, entered = make(chan struct{}), new(atomic.Int64)
	r.h.beforeAgentRun = func(context.Context) {
		entered.Add(1)
		<-gate
	}
	return gate, entered
}

func (r *agentRunRig) mustRows(runs int) {
	r.t.Helper()
	var got int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs`).Scan(&got); err != nil || got != runs {
		r.t.Fatalf("%d runs are written, want %d: %v", got, runs, err)
	}
}

func (r *agentRunRig) mustBeUnconfirmed(got agentRunReply) {
	r.t.Helper()
	if got.Code != http.StatusServiceUnavailable || got.RunID != "" || got.Status != "" || got.Retry == "" || !strings.Contains(got.Error, "exactly the same request") {
		r.t.Errorf("a start that is not written: %+v", got)
	}
}

// The checks outlast the time to answer. Neither of two same requests may name a
// run that is not written; both lead to the one that is.
func TestAgentRunIsNotConfirmedBeforeItIsWritten(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	r.serve(false)
	gate, entered := r.holdStarts()
	var both [2]agentRunReply
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() { both[i] = r.call(nil) })
	}
	wg.Wait()
	for _, got := range both {
		r.mustBeUnconfirmed(got)
	}
	if entered.Load() != 2 {
		t.Fatalf("%d starts were held, want 2", entered.Load())
	}
	r.mustRows(0)
	close(gate)
	r.eventually("the sending", func() bool { return r.sends.Load() == 1 })
	first := r.call(nil)
	if first.Code != http.StatusAccepted || first.Status != "RUNNING" {
		t.Fatalf("repeated: %+v", first)
	}
	if got := r.call(map[string]any{"run_id": first.RunID}); got.Code != http.StatusAccepted || got.RunID != first.RunID {
		t.Fatalf("asked: %+v", got)
	}
	close(r.hold)
	r.eventually("the end of the run", func() bool { return r.call(nil).Status == "COMPLETED" })
	if got := r.call(nil); got.RunID != first.RunID {
		t.Errorf("after the end: %+v, want run %s", got, first.RunID)
	}
	r.mustRows(1)
	r.mustSend(1)
}

// One of two same requests has written its run when the time is up. The other,
// which proposed an id of its own, answers with that run.
func TestAgentRunAnswersWithTheRunThatWon(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	r.h.agentAnswerWithin = 3 * time.Second
	gate, entered := r.holdStarts()
	var both [2]agentRunReply
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() { both[i] = r.call(nil) })
	}
	r.eventually("both starts", func() bool { return entered.Load() == 2 })
	gate <- struct{}{}
	wg.Wait()
	var written string
	if err := r.db.QueryRow(`SELECT id FROM pipeline_runs`).Scan(&written); err != nil {
		t.Fatal(err)
	}
	for _, got := range both {
		if got.Code != http.StatusAccepted || got.Status != "RUNNING" || got.RunID != written {
			t.Errorf("%+v, want run %s", got, written)
		}
	}
	close(gate)
	close(r.hold)
	r.eventually("the end of the run", func() bool { return r.call(nil).Status == "COMPLETED" })
	r.mustRows(1)
	r.mustSend(1)
}

// The start is refused only after the time to answer. It was never called
// running, and the same request starts it once there is room.
func TestAgentRunRefusedAfterTheAnswerWasNotRunning(t *testing.T) {
	r := newAgentRunRig(t)
	r.serve(false)
	_, release, err := r.h.runs.Acquire(t.Context(), pipeline.AcquireOpts{RunID: "busy", WorkspaceID: r.ws, PipelineID: "ar-pipe", ConcurrencyKey: "one", MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	gate, _ := r.holdStarts()
	r.mustBeUnconfirmed(r.call(nil))
	close(gate)
	if !waitForBackgroundWork(20 * time.Second) { // the first start is refused by now
		t.Fatal("the held start did not end")
	}
	r.h.agentAnswerWithin = 5 * time.Second
	if got := r.call(nil); got.Code != http.StatusTooManyRequests || got.RunID != "" {
		t.Fatalf("while busy: %+v", got)
	}
	r.mustRows(0)
	release()
	if got := r.call(nil); got.Status != "COMPLETED" {
		t.Fatalf("with room: %+v", got)
	}
	r.mustRows(1)
	r.mustSend(1)
}

// The agent is stopped while its routine is not registered yet. Nothing of the
// routine happens afterwards.
func TestAgentRunStoppedBeforeItIsRegisteredDoesNothing(t *testing.T) {
	r := newAgentRunRig(t)
	r.serve(false)
	gate, cancelled := make(chan struct{}), new(atomic.Bool)
	r.h.beforeAgentRun = func(ctx context.Context) {
		context.AfterFunc(ctx, func() { cancelled.Store(true) })
		<-gate
	}
	r.mustBeUnconfirmed(r.call(nil))
	execOrFatal(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary) VALUES('end',?,'ar-agent','ar-source','run.cancelled','user','end')`, r.ws)
	for end := time.Now().Add(3 * time.Second); !cancelled.Load() && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	if !cancelled.Load() {
		t.Error("the stop did not reach the start")
	}
	close(gate)
	if !waitForBackgroundWork(20 * time.Second) {
		t.Fatal("the start did not end")
	}
	r.mustRows(0)
	r.mustSend(0)
}

// The server waits for everything an agent's run left behind. The look after the
// agent must end with the run and with the server, not at its next tick.
func TestAgentRunLeavesNothingToWaitFor(t *testing.T) {
	for _, end := range []string{"the run ends", "the server stops"} {
		t.Run(end, func(t *testing.T) {
			r := newAgentRunRig(t)
			if end == "the server stops" {
				r.hold = make(chan struct{})
				r.serve(false)
			}
			if !waitForBackgroundWork(20 * time.Second) {
				t.Fatal("work of another test is still going")
			}
			r.h.agentStopEvery = time.Hour
			got := r.call(nil)
			if end == "the server stops" {
				if got.Status != "RUNNING" || waitForBackgroundWork(50*time.Millisecond) {
					t.Fatalf("the run is not counted while it goes on: %+v", got)
				}
				r.stop()
			} else if got.Status != "COMPLETED" {
				t.Fatalf("%+v", got)
			}
			if !waitForBackgroundWork(5 * time.Second) {
				t.Error("the server would wait for it")
			}
			r.mustSend(1)
		})
	}
}
