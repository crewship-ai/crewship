package main

import (
	"strings"
	"testing"
)

func TestComposeRefusesWritableSource(t *testing.T) {
	root := t.TempDir()
	if err := preflight(root, "", ""); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("writable input: %v", err)
	}
}
