package main

import "testing"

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
