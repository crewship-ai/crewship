package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestMemoryPublishRefusesUnscopedPath(t *testing.T) {
	for _, args := range [][]string{
		{"/tmp", "notes.md", "", "fixture"},
		{"/crew/shared/.memory", "../notes.md", "", "fixture"},
		{"/crew/agents/../.memory", "notes.md", "", "fixture"},
		{"/crew/shared/.memory", "notes.md", "unverified", "fixture"},
	} {
		if code := runMemoryPublish(args); code != 3 {
			t.Fatalf("unscoped publication code %d, want 3", code)
		}
	}
}

func TestMemoryPublishRequiresHostApproval(t *testing.T) {
	for _, input := range []string{"", "n", "!"} {
		var ready bytes.Buffer
		err := requestPublication(strings.NewReader(input), &ready)
		if ready.String() != "?" || (err == nil) != (input == "!") {
			t.Fatalf("approval %q: %v", input, err)
		}
	}
}
