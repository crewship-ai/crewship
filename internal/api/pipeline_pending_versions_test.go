package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

func TestOneTimeStartPinsAcceptedPublishedRecipe(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	ctx := context.Background()
	now := time.Now()
	in := pipeline.SaveInput{WorkspaceID: ws, Slug: "pin-once", Name: "Pin once", DefinitionJSON: `{"name":"pin-once","steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true, Author: pipeline.AuthorMeta{UserID: user, Via: pipeline.AuthoredViaUser}}
	p, err := h.store.Save(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	r := withWorkspaceUser(httptest.NewRequest("POST", "/run", nil), user, ws, "OWNER")
	rr := httptest.NewRecorder()
	h.enqueueDeferredRun(rr, r, ws, user, p, runRequestBody{FireAt: now.Add(time.Hour).Format(time.RFC3339)}, deferredOptions{})
	if rr.Code != 202 {
		t.Fatalf("enqueue: %d %s", rr.Code, rr.Body)
	}
	in.DefinitionJSON = `{"name":"pin-once","description":"changed","steps":[]}`
	if _, err = h.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	pending, err := pipeline.NewPendingRunStore(h.db).DueRuns(ctx, now.Add(2*time.Hour), 10)
	if err != nil || len(pending) != 1 || pending[0].PinnedVersion == nil || *pending[0].PinnedVersion != 1 {
		t.Fatalf("pending=%+v error=%v", pending, err)
	}
	// Atomic authoring also pins the newly archived version.
	if _, _, err = h.store.SaveWithTrigger(ctx, in, &pipeline.TriggerInput{Kind: pipeline.TriggerKindOnce, FireAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = h.db.QueryRowContext(ctx, `SELECT pinned_version FROM pending_runs WHERE id=?`, "pnd_once_"+p.ID).Scan(&version); err != nil || version != 2 {
		t.Fatalf("authoring pin=%d error=%v", version, err)
	}
	// T5: editing the recipe must not revive an explicitly cancelled start.
	if _, err := h.db.ExecContext(ctx, `UPDATE pending_runs SET status='cancelled' WHERE id=?`, "pnd_once_"+p.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.store.SaveWithTrigger(ctx, in, &pipeline.TriggerInput{Kind: pipeline.TriggerKindOnce, FireAt: now.Add(2 * time.Hour)})
	if err == nil {
		t.Fatal("T5: cancelled start was rearmed by a recipe save")
	}
	var status string
	if err := h.db.QueryRowContext(ctx, `SELECT status FROM pending_runs WHERE id=?`, "pnd_once_"+p.ID).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("cancelled state lost: %s %v", status, err)
	}
}

func TestT5PendingDispatcherExecutesPinnedArchive(t *testing.T) {
	h, _, ws := newPipelineHandlerForCRUDTest(t)
	h.SetRunner(&stubRunner{output: "unused"})
	h.SetRunStore(pipeline.NewRunStore(h.db))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	in := pipeline.SaveInput{WorkspaceID: ws, Slug: "dispatch-pin", Name: "Pinned dispatch", DefinitionJSON: `{"name":"dispatch-pin","steps":[{"id":"result","type":"transform","transform":{"input":"original","expression":"."}}]}`, LastTestRunAt: &now, LastTestRunPassed: true}
	p, err := h.store.Save(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	pending := pipeline.NewPendingRunStore(h.db)
	version := 1
	if _, _, err := pending.Enqueue(ctx, pipeline.PendingRun{ID: "pinned-dispatch", WorkspaceID: ws, PipelineID: p.ID, PipelineSlug: p.Slug, FireAt: now.Add(-time.Minute), PinnedVersion: &version}); err != nil {
		t.Fatal(err)
	}
	in.DefinitionJSON = `{"name":"dispatch-pin","steps":[{"id":"result","type":"transform","transform":{"input":"changed","expression":"."}}]}`
	if _, err := h.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	dispatcher := pipeline.NewPendingRunDispatcher(pending, h.newExecutor(), h.logger)
	dispatcher.Start(ctx)
	defer dispatcher.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status, output, hash string
		err := h.db.QueryRowContext(ctx, `SELECT status,output,definition_hash FROM pipeline_runs WHERE pipeline_id=?`, p.ID).Scan(&status, &output, &hash)
		if err == nil && status == "completed" {
			if output != "original" || hash != p.DefinitionHash {
				t.Fatalf("dispatched current recipe: %q %q", output, hash)
			}
			return
		}
		if err == nil && status == "failed" {
			t.Fatalf("pinned run failed: %q", output)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("pinned run did not complete")
}

func TestOneTimeStartReportsArchiveReadFailureAsServerError(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	now := time.Now()
	p, err := h.store.Save(context.Background(), pipeline.SaveInput{WorkspaceID: ws, Slug: "db-failure", Name: "Read failure", DefinitionJSON: `{"name":"db-failure","steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := withWorkspaceUser(httptest.NewRequest("POST", "/run", nil).WithContext(ctx), user, ws, "OWNER")
	rr := httptest.NewRecorder()
	h.enqueueDeferredRun(rr, r, ws, user, p, runRequestBody{FireAt: now.Add(time.Hour).Format(time.RFC3339)}, deferredOptions{})
	if rr.Code != 500 {
		t.Fatalf("database failure became publication conflict: %d %s", rr.Code, rr.Body)
	}
}

func TestChunkedOneTimeStartPreservesInputsAndPinnedVersion(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	h.SetRunner(&stubRunner{output: "unused"})
	h.SetRunStore(pipeline.NewRunStore(h.db))
	ctx := t.Context()
	now := time.Now()
	in := pipeline.SaveInput{WorkspaceID: ws, Slug: "chunked-pin", Name: "Chunked pin", DefinitionJSON: `{"name":"chunked-pin","agentless":true,"steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true}
	p, err := h.store.Save(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.DefinitionJSON = `{"name":"chunked-pin","agentless":true,"description":"new head","steps":[]}`
	if _, err := h.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	receivedLength := make(chan int64, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedLength <- r.ContentLength
		r = withWorkspaceUser(r, user, ws, "OWNER")
		r.SetPathValue("slug", p.Slug)
		h.Run(w, r)
	}))
	defer server.Close()
	body := `{"pinned_version":1,"inputs":{"message":"accepted input"},"fire_at":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}`
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL, io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if length := <-receivedLength; length != -1 {
		t.Fatalf("test did not send a chunked request: %d", length)
	}
	if response.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(response.Body)
		t.Fatalf("chunked scheduled start became immediate: %d %s", response.StatusCode, raw)
	}
	pending, err := pipeline.NewPendingRunStore(h.db).DueRuns(ctx, now.Add(2*time.Hour), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending=%+v error=%v", pending, err)
	}
	if pending[0].PinnedVersion == nil || *pending[0].PinnedVersion != 1 {
		t.Fatalf("lost archive pin: %+v", pending[0])
	}
	var inputs map[string]any
	if err := json.Unmarshal([]byte(pending[0].InputsJSON), &inputs); err != nil || inputs["message"] != "accepted input" {
		t.Fatalf("lost inputs: %v %v", inputs, err)
	}
	var count int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pipeline_runs WHERE pipeline_id=?`, p.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("scheduled work ran early: %d %v", count, err)
	}
	for _, tc := range []struct {
		name   string
		body   io.Reader
		status int
	}{
		{"no body", nil, http.StatusOK},
		{"empty chunked body", io.NopCloser(strings.NewReader("")), http.StatusOK},
		{"malformed chunked JSON", io.NopCloser(strings.NewReader("{")), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			<-receivedLength
			if res.StatusCode != tc.status {
				raw, _ := io.ReadAll(res.Body)
				t.Fatalf("body compatibility: %d %s", res.StatusCode, raw)
			}
		})
	}
}

func TestOneTimeStartReplaysOnlyTheCallersReceipt(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	h.SetRunner(&stubRunner{output: "unused"})
	h.SetRunStore(pipeline.NewRunStore(h.db))
	now := time.Now()
	p, err := h.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: ws, Slug: "keyed", Name: "Keyed", DefinitionJSON: `{"name":"keyed","agentless":true,"steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true})
	if err != nil {
		t.Fatal(err)
	}
	var replay string
	start := func(key string, want int) map[string]any {
		t.Helper()
		body := `{"fire_at":"` + now.Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
		r := withWorkspaceUser(httptest.NewRequest("POST", "/run", strings.NewReader(body)), user, ws, "OWNER")
		r.SetPathValue("slug", p.Slug)
		r.Header.Set("Idempotency-Key", key)
		rr := httptest.NewRecorder()
		h.Run(rr, r)
		if rr.Code != want {
			t.Fatalf("start: %d %s", rr.Code, rr.Body)
		}
		replay = rr.Header().Get("Idempotency-Replayed")
		var receipt map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	first := start("one", 202)
	if replay != "" {
		t.Fatal("new start marked as replay")
	}
	again := start("one", 202)
	if replay != "true" {
		t.Error("missing replay header")
	}
	if first["pending_id"] == nil || !reflect.DeepEqual(first, again) || again["queued"] != nil {
		t.Fatalf("receipts differ: %v / %v", first, again)
	}
	rows, err := pipeline.NewPendingRunStore(h.db).DueRuns(t.Context(), now.Add(2*time.Hour), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("got %d rows: %v", len(rows), err)
	}
	if _, err := h.db.ExecContext(t.Context(), "UPDATE pending_runs SET status='cancelled' WHERE id=?", first["pending_id"]); err != nil {
		t.Fatal(err)
	}
	if start("one", 409)["pending_status"] != "cancelled" {
		t.Fatal("lost cancelled receipt")
	}
	if start("two", 202)["pending_id"] == first["pending_id"] || start("", 202)["pending_id"] == start("", 202)["pending_id"] {
		t.Fatal("independent starts coalesced")
	}
}

func TestOneTimeStartKeyScope(t *testing.T) {
	id := scheduledStartID("ws", "p", "user", "key")
	if id == "" || scheduledStartID("ws", "p", "user", "") != "" {
		t.Fatal("incorrect optional key handling")
	}
	for _, other := range []string{scheduledStartID("other", "p", "user", "key"), scheduledStartID("ws", "other", "user", "key"), scheduledStartID("ws", "p", "other", "key"), queuedStartID("ws", "p", "key")} {
		if other == id {
			t.Fatal("shared key across start scopes")
		}
	}
}

func TestOneTimeStartConcurrentReplayAndConflict(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	newHandler := func() *PipelineHandler {
		next := NewPipelineHandler(h.db, h.logger, nil, nil)
		next.SetRunner(&stubRunner{output: "unused"})
		next.SetRunStore(pipeline.NewRunStore(h.db))
		return next
	}
	now := time.Now().UTC().Truncate(time.Second)
	in := pipeline.SaveInput{WorkspaceID: ws, Slug: "overlap", Name: "Overlap", DefinitionJSON: `{"name":"overlap","agentless":true,"steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true}
	if _, err := h.store.Save(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	at := now.Add(time.Hour)
	post := func(handler *PipelineHandler, role, when, fields string) *httptest.ResponseRecorder {
		body := `{"fire_at":"` + when + `"` + fields + `}`
		r := withWorkspaceUser(httptest.NewRequest("POST", "/run", strings.NewReader(body)), user, ws, role)
		r.SetPathValue("slug", in.Slug)
		r.Header.Set("Idempotency-Key", "lost-response")
		rec := httptest.NewRecorder()
		handler.Run(rec, r)
		return rec
	}
	when := at.Format(time.RFC3339)
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func(handler *PipelineHandler) { responses <- post(handler, "OWNER", when, "") }(newHandler())
	}
	first, second := <-responses, <-responses
	if first.Code != 202 || second.Code != 202 || first.Body.String() != second.Body.String() {
		t.Fatalf("concurrent starts: %d %s / %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var receipt struct {
		ID string `json:"pending_id"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &receipt); err != nil || receipt.ID == "" {
		t.Fatal("missing pending ID")
	}
	in.DefinitionJSON = `{"name":"overlap","agentless":true,"description":"new head","steps":[]}`
	if _, err := h.store.Save(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	restarted := newHandler()
	check := func(role, stamp, fields string, want int) string {
		t.Helper()
		rec := post(restarted, role, stamp, fields)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", stamp, fields, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	if got := check("OWNER", at.In(time.FixedZone("other", 3600)).Format(time.RFC3339), "", 202); got != first.Body.String() {
		t.Fatalf("new receipt: %s", got)
	}
	check("MEMBER", when, "", 403)
	check("OWNER", "bad", "", 400)
	check("OWNER", when, `,"ttl_seconds":1`, 400)
	check("OWNER", at.Add(time.Second).Format(time.RFC3339), "", 409)
	for _, change := range []string{`,"inputs":{"x":1}`, `,"tags":["other"]`, `,"metadata":{"a":1}`, `,"tier_override":"fast"`, `,"priority":5`, `,"pinned_version":2`} {
		check("OWNER", when, change, 409)
	}
	past := now.Add(-time.Hour).Format(time.RFC3339)
	if _, err := h.db.ExecContext(t.Context(), `UPDATE pending_runs SET fire_at=?,status='fired',reason_code='recovery_unknown' WHERE id=?`, past, receipt.ID); err != nil {
		t.Fatal(err)
	}
	if got := check("OWNER", past, "", 202); !strings.Contains(got, "UNKNOWN") {
		t.Fatalf("uncertain start: %s", got)
	}
	seedFiredReceipt(t, h.db, receipt.ID, "run-done", user)
	if got := check("OWNER", past, "", 200); !strings.Contains(got, "run-done") {
		t.Fatalf("missing run link: %s", got)
	}
}

func TestDelayedStartReplaysOriginalDeadline(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	h.SetRunner(&stubRunner{output: "unused"})
	h.SetRunStore(pipeline.NewRunStore(h.db))
	now := time.Now()
	p, err := h.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: ws, Slug: "keyed", Name: "Keyed", DefinitionJSON: `{"name":"keyed","agentless":true,"steps":[]}`, LastTestRunAt: &now, LastTestRunPassed: true})
	if err != nil {
		t.Fatal(err)
	}
	start := func(body string, want int) map[string]any {
		t.Helper()
		r := withWorkspaceUser(httptest.NewRequest("POST", "/run", strings.NewReader(body)), user, ws, "OWNER")
		r.SetPathValue("slug", p.Slug)
		r.Header.Set("Idempotency-Key", "same")
		rr := httptest.NewRecorder()
		h.Run(rr, r)
		if rr.Code != want {
			t.Fatalf("start: %d %s", rr.Code, rr.Body)
		}
		var receipt map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	const original = `{"delay_seconds":90,"ttl_seconds":180}`
	first := start(original, 202)
	again := start(original, 202)
	if first["pending_id"] == nil || !reflect.DeepEqual(first, again) || again["queued"] != nil {
		t.Fatalf("receipts differ: %v / %v", first, again)
	}
	start(`{"delay_seconds":91,"ttl_seconds":180}`, 409)
	start(`{"delay_seconds":90,"ttl_seconds":181}`, 409)
	start(`{"delay_seconds":90,"ttl_seconds":180,"inputs":{"x":"other"}}`, 409)
	rows, err := pipeline.NewPendingRunStore(h.db).DueRuns(t.Context(), now.Add(2*time.Minute), 10)
	if err != nil || len(rows) != 1 || first["fire_at"] != rows[0].FireAt.Format(time.RFC3339Nano) {
		t.Fatalf("rows=%d receipt=%v err=%v", len(rows), first, err)
	}
}
