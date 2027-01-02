package main

import (
	"strings"
	"testing"
)

func TestSetupCodeRefusedSaysWhereTheCodeIs(t *testing.T) {
	for sent, want := range map[bool]string{false: "setup code is missing", true: "not the server's current one"} {
		got := setupCodeRefused(sent)
		for _, part := range []string{want, "bootstrap-token", "sudo", "--setup-token-file /var/lib/crewship/bootstrap-token"} {
			if !strings.Contains(got, part) {
				t.Errorf("setupCodeRefused(%t) = %q, want it to name %q", sent, got, part)
			}
		}
	}
}
