package managedlaunch

import (
	"os"
	"strings"
	"testing"
)

func TestCodexHostSupport(t *testing.T) {
	docker := func(string) (os.FileInfo, error) { return nil, nil }
	native := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	err := codexHostError(1001, docker)
	if err == nil || codexHostError(1001, native) != nil || codexHostError(1003, docker) != nil {
		t.Fatal("wrong installation decision")
	}
	for _, option := range []string{"Claude Code", "MINIMAL", "qualified native"} {
		if !strings.Contains(err.Error(), option) {
			t.Fatal(err)
		}
	}
}
