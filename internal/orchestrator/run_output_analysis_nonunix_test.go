//go:build !unix

package orchestrator

import "testing"

// Only retained-output cases need protected Unix host capture. Keep the
// live CLI parser and span tests running on every platform.
func retainedAnalysisFixture(t *testing.T, adapter, stdout, stderr string, code int, reasons ...string) (*Orchestrator, RunState) {
	t.Helper()
	t.Skip("retained output requires Unix host capture")
	return nil, RunState{}
}
