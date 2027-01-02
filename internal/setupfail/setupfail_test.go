package setupfail

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const raw = `postCreateCommand "setup --key MARK-COMMAND" exited with code 1: MARK-OUTPUT`

func TestAFailureNamesItsStepAndNeverItsText(t *testing.T) {
	cause := errors.New(raw)
	for name, tc := range map[string]struct {
		err  *Error
		want string
	}{
		"exit":       {Exit("postCreateCommand", "", 7, raw, cause).At(2, 3), "environment setup failed at step postCreateCommand, command 2 of 3, exit code 7: the cause is not shown because it may contain private data"},
		"feature":    {Exit("install.sh", "node", 1, "write: no space left on device "+raw, nil), "environment setup failed at step install.sh (feature node), exit code 1: the server does not have enough free disk space"},
		"no command": {Wrap("agent_home", "", fmt.Errorf("%s: %w", raw, context.DeadlineExceeded)), "environment setup failed at step agent_home: it did not finish in time"},
		"odd names":  {Exit("step MARK", "MARK\nnode", 1, raw, nil), "environment setup failed, exit code 1: the cause is not shown because it may contain private data"},
		"build":      {Build("image_build", " \n", errors.New("exit")), "environment setup failed at step image_build: the build tool ended without any output, which usually means it did not reach the container runtime"},
		"unknown":    {&Error{Kind: "MARK"}, "environment setup failed: the cause is not shown because it may contain private data"},
	} {
		got := tc.err.Error()
		if got != tc.want {
			t.Errorf("%s: %s", name, got)
		}
		if again := Text(got); again != got {
			t.Errorf("%s: a reader gets %q", name, again)
		}
	}
}

func TestTheCauseAndTheStepSurviveWrapping(t *testing.T) {
	sentinel := errors.New("sentinel")
	inner := Exit("postCreateCommand", "", 1, raw, sentinel).At(1, 1)
	got := From(fmt.Errorf("provision MARK: %w", AtStep("container_create", inner)))
	if !errors.Is(got, sentinel) || got.Error() != inner.Error() {
		t.Fatalf("got %v", got)
	}
	got = From(AtStep("container_create", fmt.Errorf("%s: %w", raw, sentinel)))
	if !errors.Is(got, sentinel) || got.Step != "container_create" || strings.Contains(got.Error(), "MARK") {
		t.Fatalf("got %v", got)
	}
	if From(nil) != nil {
		t.Fatal("no failure became one")
	}
}

// A retry is decided as before the text was dropped.
func TestARetryIsDecidedFromTheOutput(t *testing.T) {
	for output, want := range map[string]bool{
		"curl: (56) Recv failure": true, "Hash Sum mismatch": true, "unexpected EOF": true,
		"E: Unable to locate package x": false, "connection refused": false, raw: false,
	} {
		if got := IsTransient(fmt.Errorf("build: %w", Exit("install.sh", "f", 1, output, nil))); got != want {
			t.Errorf("%q from a command: %v", output, got)
		}
		if got := IsTransient(errors.New(output)); got != want {
			t.Errorf("%q from an error: %v", output, got)
		}
	}
	if IsTransient(nil) {
		t.Error("no failure is a retry")
	}
}

func TestAStoredTextKeepsOnlyItsKind(t *testing.T) {
	const hidden = "environment setup failed: the cause is not shown because it may contain private data"
	for stored, want := range map[string]string{
		"": "", NoBuildSlot: NoBuildSlot, KeptChanging: KeptChanging,
		raw: hidden, hidden + " MARK": hidden, NoBuildSlot + " MARK": hidden,
		"provision: write x: no space left on device: " + raw:                                                                            "environment setup failed: the server does not have enough free disk space",
		"environment setup failed at step a MARK: it did not finish in time":                                                             hidden,
		"environment setup failed at step postCreateCommand: MARK":                                                                       hidden,
		"environment setup failed at step a: the cause is not shown because it may contain private data\nMARK-OUTPUT: an internal error": hidden,
	} {
		if got := Text(stored); got != want {
			t.Errorf("Text(%q) = %q", stored, got)
		}
	}
}
