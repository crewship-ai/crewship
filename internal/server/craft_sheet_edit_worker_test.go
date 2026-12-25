//go:build real_gridcraft_engine && !linux && !craftpackages

package server

import (
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == craftsession.WorkerFlag {
		os.Exit(craftengine.WorkerMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(runSheetTests(m))
}
