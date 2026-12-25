package main

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestPipelineRunScheduleReceipt(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	flagFormat = "json"
	const fireAt = "2027-01-06T08:30:00Z"
	setFlagCov(t, pipelineRunCmd, "fire-at", fireAt)
	path := pipelinesPathCov() + "/email-fetch/run"
	stub.OnPost(path, clitest.JSONResponse(202, map[string]any{
		"status": "SCHEDULED", "pending_id": "p1", "fire_at": fireAt,
		"pinned_version": 7, "priority": 0, "coalesced": false,
	}))
	out, err := captureStdoutCov(t, func() error {
		return pipelineRunCmd.RunE(pipelineRunCmd, []string{"email-fetch"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got["pending_id"] != "p1" || got["fire_at"] != fireAt || got["pinned_version"] != float64(7) || got["priority"] != float64(0) {
		t.Fatalf("incomplete schedule receipt: %v", got)
	}
}

func TestPipelineRunUnknownReceipt(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	flagFormat = "json"
	setFlagCov(t, pipelineRunCmd, "delay", "90")
	stub.OnPost(pipelinesPathCov()+"/demo/run", clitest.JSONResponse(202, map[string]any{"pending_id": "pending-one", "status": "UNKNOWN", "reason": "recovery_unknown"}))
	out, err := captureStdoutCov(t, func() error { return pipelineRunCmd.RunE(pipelineRunCmd, []string{"demo"}) })
	var got map[string]any
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["status"] != "UNKNOWN" || got["pending_id"] != "pending-one" || got["reason"] != "recovery_unknown" {
		t.Fatalf("lost receipt: %q %v", out, err)
	}
}
