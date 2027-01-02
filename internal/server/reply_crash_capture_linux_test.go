//go:build linux && !integration

package server

// The protected host capture transport for TestFinishedReplySurvivesKillDuringInventory.
// Integration builds bind the same private argument to the real Docker executor.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

func init() {
	replyCrashRetainedContainer = func(c replyCrashContainer) provider.ContainerProvider {
		return replyCrashCaptureContainer{c}
	}
	if len(os.Args) != 2 || os.Args[1] != "--internal-run-capture" {
		return
	}
	input, err := runoutput.ReadHostInput(os.Stdin)
	if err == nil {
		_, err = runoutput.CaptureHost(context.Background(), input, replyCrashExecutor{})
	}
	if err != nil {
		os.Exit(125)
	}
	os.Exit(0)
}

type replyCrashExecutor struct{}

func (replyCrashExecutor) Start(context.Context, runoutput.HostCommand) (*runoutput.HostExecution, error) {
	return &runoutput.HostExecution{ID: "host-exec", Stdout: io.NopCloser(strings.NewReader(replyCrashOutput)), Stderr: io.NopCloser(strings.NewReader(""))}, nil
}
func (replyCrashExecutor) Inspect(context.Context, string) (bool, int, error) { return false, 0, nil }
func (replyCrashExecutor) Stop(context.Context, string) error {
	return errors.New("the fixture ends on its own")
}

type replyCrashCaptureContainer struct{ replyCrashContainer }

func (replyCrashCaptureContainer) SupportsHostCapture() bool { return true }
func (replyCrashCaptureContainer) QualifyHostCapture(context.Context, string) (provider.HostCapture, error) {
	return provider.HostCapture{Qualified: true}, nil
}
func (replyCrashCaptureContainer) PrepareHostCapture(context.Context, provider.ExecConfig, string, []string) (string, json.RawMessage, error) {
	return "unix:///synthetic-test-only", json.RawMessage(`{}`), nil
}
func (replyCrashCaptureContainer) RestoreHostCapture(runoutput.HostInput, string) (runoutput.HostExecutor, io.Closer, error) {
	return replyCrashExecutor{}, io.NopCloser(strings.NewReader("")), nil
}
