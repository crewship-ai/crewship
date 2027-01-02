//go:build craftpackages && !(linux && real_gridcraft_engine)

package server

import (
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
)

// The test binary is the engine worker too, as the server binary is in
// production, so the package tests run the engine the server runs: a worker
// process (craftServerEngine).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == craftsession.WorkerFlag {
		os.Exit(craftengine.WorkerMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}
