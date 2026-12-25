package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// routine run --wait: a WAITING receipt keeps polling until the approval
// resolves and the run completes; without --wait the receipt returns
// immediately (existing behaviour, pinned here so --wait can't regress it).

func TestRoutineRunWait_WaitingRunCompletes(t *testing.T) {
	s := clitest.NewStubServer()
	defer s.Close()

	s.OnPost("/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipelines/deploy-gate/run",
		clitest.JSONResponse(200, map[string]any{
			"run_id": "prun_w", "status": "WAITING",
			"waitpoint_token": "wp_tok", "current_step": "approve",
		}))
	s.OnGet("/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipeline-runs/prun_w",
		clitest.JSONResponse(200, map[string]any{
			"id": "prun_w", "status": "completed", "output": "shipped",
			"cost_usd": 0.01, "duration_ms": 1200,
		}))

	covSetupCli10(t, s.URL())
	setFlagCovCli10(t, pipelineRunCmd, "wait", "true")
	setFlagCovCli10(t, pipelineRunCmd, "wait-timeout", (5 * time.Second).String())
	pipelineRunCmd.SetContext(context.Background())

	out, err := captureStdoutCovCli10(t, func() error {
		return pipelineRunCmd.RunE(pipelineRunCmd, []string{"deploy-gate"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "COMPLETED") {
		t.Errorf("expected final COMPLETED outcome, got: %q", out)
	}
	if !strings.Contains(out, "shipped") {
		t.Errorf("expected final output in stdout, got: %q", out)
	}
	if got := len(s.CallsFor("GET", "/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipeline-runs/prun_w")); got < 1 {
		t.Errorf("pipeline-run polls = %d, want >= 1", got)
	}
}

func TestRoutineRunWithoutWait_WaitingReturnsReceiptImmediately(t *testing.T) {
	s := clitest.NewStubServer()
	defer s.Close()

	s.OnPost("/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipelines/deploy-gate/run",
		clitest.JSONResponse(200, map[string]any{
			"run_id": "prun_x", "status": "WAITING",
			"waitpoint_token": "wp_tok2", "current_step": "approve",
		}))

	covSetupCli10(t, s.URL())
	pipelineRunCmd.SetContext(context.Background())

	out, err := captureStdoutCovCli10(t, func() error {
		return pipelineRunCmd.RunE(pipelineRunCmd, []string{"deploy-gate"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "wp_tok2") {
		t.Errorf("expected waitpoint token in receipt, got: %q", out)
	}
	if got := len(s.CallsFor("GET", "/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipeline-runs/prun_x")); got != 0 {
		t.Errorf("pipeline-run polls = %d, want 0 without --wait", got)
	}
}

func TestRoutineRunExplainsCancellation(t *testing.T) {
	for _, status := range []string{"CANCELLED", "IN_PROGRESS", "truncated"} {
		t.Run(status, func(t *testing.T) {
			s := clitest.NewStubServer()
			defer s.Close()
			covSetupCli10(t, s.URL())
			pipelineRunCmd.SetContext(context.Background())
			async := status == "IN_PROGRESS"
			setFlagCovCli10(t, pipelineRunCmd, "async", strconv.FormatBool(async))
			setFlagCovCli10(t, pipelineRunCmd, "wait", "true")
			setFlagCovCli10(t, pipelineRunCmd, "idempotency-key", "one-launch")
			const reason = "client disconnected before approval"
			path := "/api/v1/workspaces/" + covWorkspaceIDCli10 + "/pipelines/deploy-gate/run"
			s.OnPost(path, clitest.JSONResponse(200, map[string]any{"run_id": "prun_w", "status": status, "error_message": reason}))
			if status == "truncated" {
				s.OnPost(path, func(_ *http.Request, _ []byte) (int, []byte, string) {
					return 200, []byte(`{"run_id":`), "application/json"
				})
			}
			s.OnGet("/api/v1/workspaces/"+covWorkspaceIDCli10+"/pipeline-runs/prun_w", clitest.JSONResponse(200, map[string]any{"id": "prun_w", "status": "cancelled", "error_message": reason}))
			out, err := captureStdoutCovCli10(t, func() error { return pipelineRunCmd.RunE(pipelineRunCmd, []string{"deploy-gate"}) })
			if err == nil || len(s.CallsFor("POST", path)) != 1 {
				t.Fatalf("expected one attempt and failure: %s %v", out, err)
			}
			if status == "truncated" {
				if !strings.Contains(err.Error(), "--async --wait --idempotency-key") || !strings.Contains(err.Error(), "check") {
					t.Fatal(err)
				}
			} else if !strings.Contains(out+err.Error(), reason) {
				t.Fatalf("missing reason: %s %v", out, err)
			}
		})
	}
}

func TestRoutineRunTimeoutAdvice(t *testing.T) {
	err := routineStartUnconfirmed(context.DeadlineExceeded, false, "original")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "same idempotency key") || !strings.Contains(err.Error(), "--idempotency-key original") || !strings.Contains(err.Error(), "Completed steps") || !strings.Contains(err.Error(), "--async --wait --idempotency-key") {
		t.Fatal(err)
	}
	if strings.Contains(routineStartUnconfirmed(context.Canceled, true, "").Error(), "synchronous run") {
		t.Fatal("background run labelled synchronous")
	}
}
