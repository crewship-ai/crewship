package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDatasetWaitAgentIdleWaitsForTheRunningRunToFinish(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents/alex/runs" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls < 3 {
			w.Write([]byte(`[{"status":"RUNNING"},{"status":"COMPLETED"}]`))
			return
		}
		w.Write([]byte(`[{"status":"COMPLETED"},{"status":"CANCELLED"}]`))
	}))
	defer srv.Close()
	client := cli.NewClient(srv.URL, "t", "ws")
	if err := datasetWaitAgentIdle(context.Background(), client, "alex", time.Millisecond); err != nil || calls != 3 {
		t.Fatalf("err %v after %d polls", err, calls)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	calls = 0
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"status":"QUEUED"}]`))
	})
	if err := datasetWaitAgentIdle(ctx, client, "alex", time.Millisecond); err == nil {
		t.Fatal("a busy agent was reported idle")
	}
}
