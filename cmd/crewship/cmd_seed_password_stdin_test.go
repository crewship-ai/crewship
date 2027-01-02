package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestSeedPasswordStdin(t *testing.T) {
	const marker = " synthetic-bootstrap-only "
	for _, mode := range []string{"ok", "echoed-error", "empty", "blank", "conflict", "empty-flag", "full", "tour", "interactive", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			s := covSeedStub(t)
			covSetupRunSeed(t, s)
			t.Setenv(seedCodexAuthFileEnv, "")
			t.Setenv("SEED_ANTHROPIC_API_KEY", "")
			covSetFlag(t, seedCmd, "offline-demo", "true")
			covSetFlag(t, seedCmd, "offline-codex", "true")
			covSetFlag(t, seedCmd, "password-stdin", "true")
			token := strings.Repeat("a", 64)
			file := filepath.Join(t.TempDir(), "bootstrap-token")
			if err := os.WriteFile(file, []byte(token), 0600); err != nil {
				t.Fatal(err)
			}
			covSetFlag(t, seedCmd, "setup-token-file", file)
			input := marker + "\r\n"
			switch mode {
			case "echoed-error":
				s.OnPost("/api/v1/bootstrap", clitest.ErrorResponse(400, marker))
			case "empty":
				input = "\n"
			case "blank":
				input = " \t\r\n"
			case "conflict":
				covSetFlag(t, seedCmd, "password", marker)
			case "empty-flag":
				covSetFlag(t, seedCmd, "password", "")
			case "interactive":
				covSetFlag(t, seedCmd, "nuke", "true")
			case "full", "tour":
				covSetFlag(t, seedCmd, "offline-demo", "false")
				covSetFlag(t, seedCmd, "offline-codex", "false")
				t.Setenv("SEED_ANTHROPIC_API_KEY", "fixture")
				if mode == "full" {
					flagWorkspace = covSeedWSID
					covSetFlag(t, seedCmd, "dataset", "full")
				} else {
					covSetFlag(t, seedCmd, "ui-tour", "true")
				}
			case "oversize":
				input = strings.Repeat("x", 65537)
			}
			prior := seedCmd.InOrStdin()
			seedCmd.SetIn(strings.NewReader(input))
			t.Cleanup(func() { seedCmd.SetIn(prior) })
			out, err := covCaptureStdout(t, func() error { return runSeed(seedCmd, nil) })
			if strings.Contains(out, strings.TrimSpace(marker)) || strings.Contains(out, "Using dev default") || (err != nil && strings.Contains(err.Error(), strings.TrimSpace(marker))) {
				t.Fatal("password disclosure or fallback")
			}
			if mode != "ok" && mode != "echoed-error" {
				if err == nil || len(s.Calls()) != 0 {
					t.Fatal("expected rejection before requests")
				}
				return
			}
			if (mode == "ok") != (err == nil) {
				t.Fatal("unexpected bootstrap result")
			}
			calls := s.CallsFor("POST", "/api/v1/bootstrap")
			if len(calls) != 1 || covJSONBody(t, calls[0].Body)["password"] != marker {
				t.Fatal("stdin password changed")
			}
			if covJSONBody(t, calls[0].Body)["setup_token"] != token || calls[0].Headers.Get("X-Setup-Token") != "" {
				t.Fatal("setup code must travel in the request body alongside the stdin password")
			}
		})
	}
}
