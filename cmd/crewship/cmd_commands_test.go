package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// `crewship commands` is the agent-facing capability manifest: the full
// cobra tree (names, flags, arg shapes) as JSON, so an agent discovers
// what the CLI can do without scraping --help page by page.

func TestCommandsCmd_JSONManifestParsesAndCoversTree(t *testing.T) {
	saveCLIState(t)
	cliCfg = nil
	flagFormat = "json"
	commandsCmd.SetContext(context.Background())

	out, err := captureStdoutCovCli10(t, func() error {
		return commandsCmd.RunE(commandsCmd, nil)
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}

	var manifest struct {
		Version  string `json:"version"`
		Commands []struct {
			Path     string `json:"path"`
			Short    string `json:"short"`
			Flags    []any  `json:"flags"`
			Commands []struct {
				Path string `json:"path"`
			} `json:"commands"`
		} `json:"commands"`
		GlobalFlags []struct {
			Name string `json:"name"`
		} `json:"global_flags"`
	}
	if jerr := json.Unmarshal([]byte(out), &manifest); jerr != nil {
		t.Fatalf("manifest does not parse: %v", jerr)
	}
	if len(manifest.Commands) < 30 {
		t.Errorf("manifest has %d top-level commands, expected the full tree (>=30)", len(manifest.Commands))
	}

	var sawRoutineRun, sawWait bool
	for _, c := range manifest.Commands {
		if c.Path == "wait" {
			sawWait = true
		}
		if c.Path == "routine" {
			for _, sub := range c.Commands {
				if sub.Path == "routine run" {
					sawRoutineRun = true
				}
			}
		}
	}
	if !sawWait || !sawRoutineRun {
		t.Errorf("manifest missing expected entries: wait=%t, routine run=%t", sawWait, sawRoutineRun)
	}

	var sawFormatFlag bool
	for _, gf := range manifest.GlobalFlags {
		if gf.Name == "format" {
			sawFormatFlag = true
		}
	}
	if !sawFormatFlag {
		t.Error("global_flags missing --format")
	}
}

func TestCommandsCmd_TableModeIsHumanTree(t *testing.T) {
	saveCLIState(t)
	cliCfg = nil
	flagFormat = ""
	commandsCmd.SetContext(context.Background())

	out, err := captureStdoutCovCli10(t, func() error {
		return commandsCmd.RunE(commandsCmd, nil)
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "routine") || !strings.Contains(out, "wait") {
		t.Errorf("tree output missing commands: %q", out[:min(len(out), 400)])
	}
}

// Every command the help lists says what it does.
func TestEveryVisibleCommandHasADescription(t *testing.T) {
	var check func([]commandManifest)
	seen := 0
	check = func(cmds []commandManifest) {
		for _, c := range cmds {
			seen++
			if strings.TrimSpace(c.Short) == "" {
				t.Errorf("crewship %s has no short description", c.Path)
			}
			check(c.Commands)
		}
	}
	check(collectCommands(rootCmd, "", true))
	if seen < 500 {
		t.Errorf("only %d commands checked", seen)
	}
}
func TestCommandsBuiltinsOnly(t *testing.T) {
	guardCLIState(t)
	saveCLIState(t)
	cliCfg = nil
	flagFormat = "json"
	personal := makeSlashCobra(cli.SlashCommand{Name: "personal-fixture", Description: "private command"})
	rootCmd.AddCommand(personal)
	t.Cleanup(func() { rootCmd.RemoveCommand(personal) })
	run := func(args ...string) (commandsManifest, error) {
		t.Helper()
		out, err := captureStdoutCovCli10(t, func() error { return commandsCmd.RunE(commandsCmd, args) })
		var manifest commandsManifest
		if err == nil {
			err = json.Unmarshal([]byte(out), &manifest)
		}
		return manifest, err
	}
	all, err := run()
	if err != nil || findCommandManifest(all.Commands, personal.Name()) == nil {
		t.Fatalf("default manifest lost personal command: %v", err)
	}
	if err := commandsCmd.Flags().Set("builtins-only", "true"); err != nil {
		t.Fatal(err)
	}
	builtins, err := run()
	if err != nil {
		t.Fatal(err)
	}
	if findCommandManifest(builtins.Commands, personal.Name()) != nil {
		t.Fatal("personal command in built-in manifest")
	}
	if _, err := run(personal.Name()); cli.ExitCodeFor(err) != cli.ExitNotFound {
		t.Fatalf("focused personal command should be unavailable: %v", err)
	}
	// This subcommand and its flags are registered by a factory at startup.
	approve := findCommandManifest(builtins.Commands, "page artifact clients approve")
	if approve == nil || !approve.Runnable {
		t.Fatal("missing dynamically registered approval command")
	}
	for _, flag := range approve.Flags {
		if flag.Name == "version" && flag.Required && flag.Type == "int64" {
			return
		}
	}
	t.Fatal("missing required --version flag")
}
