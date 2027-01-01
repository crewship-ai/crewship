//go:build conformance

package orchestrator

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDiagWriteProbes writes the product's own Stop probes for the diagnosis in
// internal/provider/docker to run inside a real crew container.
func TestDiagWriteProbes(t *testing.T) {
	dir := os.Getenv("DIAG_PROBES")
	if dir == "" {
		t.Skip("DIAG_PROBES is not set")
	}
	const pidFile, home = "/tmp/crewship-direct-diagrun.pid", containerRunHomeRoot + "/agent/diagrun"
	for name, script := range map[string]string{
		"look.sh": runTreeStopProbe(pidFile, home, noStopSignal, []string{sinceRunStart}, false) + "echo NO-RECORD",
		"stop.sh": runTreeStopProbe(pidFile, home, "KILL", []string{sinceRunStart}, false) + "echo NO-RECORD",
		"left.sh": "read -r crewship_p crewship_since < " + pidFile + "\n" + LeftProcessProbe("diagrun", "/proc"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
