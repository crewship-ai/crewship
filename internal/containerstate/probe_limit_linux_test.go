package containerstate

import (
	osexec "os/exec"
	"testing"
	"time"
)

// Uses the image's real timeout(1): the hung package manager must be gone.
func TestHungPackageManagerIsKilled(t *testing.T) {
	dir := t.TempDir()
	writeTool(t, dir, "npm", "exec sleep 60")
	start := time.Now()
	cmd := osexec.Command("/bin/sh", "-c", npmScript, "crewship-inventory", "1")
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	// Output returns only when nothing holds the pipe any more.
	if out, err := cmd.Output(); err != nil || len(out) != 0 {
		t.Fatalf("output %q, %v", out, err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("the hung process lived %s", took)
	}
}
