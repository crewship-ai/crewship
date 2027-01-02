package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The machine that runs the tests has zone files of its own, so loading a zone
// here would prove nothing about the image.
func TestBinaryBringsTimeZones(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Fields(string(out)), "time/tzdata") {
		t.Fatal("the binary has no time zones of its own; the official image has none either")
	}
}
